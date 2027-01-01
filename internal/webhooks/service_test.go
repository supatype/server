package webhooks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
	"github.com/supatype/server/internal/serverdb"
)

func scratchWebhookPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("SUPATYPE_TEST_DSN")
	if dsn == "" {
		t.Skip("set SUPATYPE_TEST_DSN (a superuser) to run the webhook tests against Postgres")
	}
	name := fmt.Sprintf("st_webhooks_%d", time.Now().UnixNano())
	adminExec(t, dsn, "CREATE DATABASE "+name)
	t.Cleanup(func() { adminExec(t, dsn, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := pgxpool.New(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	for _, sql := range []string{
		`do $$ declare r text; begin foreach r in array array['anon','authenticated','service_role'] loop
			if not exists (select 1 from pg_roles where rolname = r) then execute format('create role %I nologin', r); end if;
		end loop; end $$`,
		`create schema integrations`,
	} {
		if _, err := pool.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	set, err := store.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if err := serverdb.Migrate(context.Background(), pool, set); err != nil {
		t.Fatal(err)
	}
	return pool, u.String()
}

func adminExec(t *testing.T, dsn string, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	for _, sql := range stmts {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

type fakeSender struct {
	mu      sync.Mutex
	queue   []outbound.Result
	calls   []outbound.Delivery
	address string
	key     []byte
}

func (f *fakeSender) Send(_ context.Context, del outbound.Delivery, address string, key []byte) outbound.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, del)
	f.address, f.key = address, key
	if len(f.queue) == 0 {
		return outbound.Result{Outcome: outbound.Delivered, Status: 204}
	}
	res := f.queue[0]
	f.queue = f.queue[1:]
	return res
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeLease struct{}

func (fakeLease) Alive(context.Context) bool { return true }
func (fakeLease) Release(context.Context)    {}

type fakeLeader struct{}

func (fakeLeader) TryAcquire(context.Context) (schedules.Lease, error) { return fakeLease{}, nil }

func testManifest() *proxy.RouteManifest {
	return &proxy.RouteManifest{
		Schema: "public",
		Webhooks: proxy.Webhooks{
			"posts": {
				"postEvents": {
					Model:  "Post",
					Events: []string{"create", "update", "delete"},
					URL:    proxy.WebhookURL{URL: "https://example.com/hooks/posts"},
					Secret: proxy.EnvRef{Env: "POST_WEBHOOK_SECRET"},
				},
			},
		},
	}
}

func testSecret(name string) (string, bool) {
	if name != "POST_WEBHOOK_SECRET" {
		return "", false
	}
	return "whsec_" + base64.StdEncoding.EncodeToString([]byte("test-signing-secret")), true
}

func foldInsert(t *testing.T, svc *Service, lsn string) {
	t.Helper()
	txn := changelog.WebhookTxn{
		CommitLSN: lsn,
		Changes: []changelog.WebhookChange{{
			Schema: "public", Table: "posts", Op: "insert",
			Row: map[string]json.RawMessage{"id": json.RawMessage(`1`), "title": json.RawMessage(`"hello"`)},
		}},
	}
	if err := svc.Fold(context.Background(), []changelog.WebhookTxn{txn}); err != nil {
		t.Fatal(err)
	}
}

// A failed delivery is retried after the backoff, does not fire early, and is delivered on the
// second attempt with the same idempotency id.
func TestFailedDeliveryRetriesWithBackoff(t *testing.T) {
	pool, _ := scratchWebhookPool(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	sender := &fakeSender{queue: []outbound.Result{
		{Outcome: outbound.Retry, Status: 503, Reason: "the target answered 503"},
		{Outcome: outbound.Delivered, Status: 204},
	}}
	svc := New(Deps{
		Manifest: testManifest,
		Leader:   fakeLeader{},
		Sender:   sender,
		Secret:   testSecret,
		Now:      func() time.Time { return now },
		Jitter:   func(d time.Duration) time.Duration { return d },
	})
	svc.Attach(NewStore(pool))
	foldInsert(t, svc, "0/10")

	svc.Step(ctx) // attempt 1, fails with 503
	if sender.count() != 1 {
		t.Fatalf("first step sent %d attempts, want 1", sender.count())
	}
	deliveries, err := svc.Deliveries(ctx, "postEvents", 10, 0)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("deliveries = %+v, %v", deliveries, err)
	}
	first := deliveries[0]
	if first.Status != StatusRetrying || first.Attempts != 1 || len(first.AttemptLog) != 1 {
		t.Fatalf("after first failure = %+v", first)
	}
	if first.NextAttemptAt == nil || !first.NextAttemptAt.Equal(now.Add(30*time.Second)) {
		t.Errorf("next attempt = %v, want %v", first.NextAttemptAt, now.Add(30*time.Second))
	}
	if sender.calls[0].ID != first.ID || sender.address != "https://example.com/hooks/posts" || len(sender.key) == 0 {
		t.Errorf("first send targeted %q with id %q key %d bytes", sender.address, sender.calls[0].ID, len(sender.key))
	}

	now = now.Add(29 * time.Second)
	svc.Step(ctx) // not due yet
	if sender.count() != 1 {
		t.Fatalf("a retry fired early: %d attempts", sender.count())
	}

	now = now.Add(2 * time.Second)
	svc.Step(ctx) // attempt 2, delivered
	if sender.count() != 2 {
		t.Fatalf("after backoff %d attempts, want 2", sender.count())
	}
	if sender.calls[0].ID != sender.calls[1].ID {
		t.Errorf("retry changed the delivery id: %q then %q", sender.calls[0].ID, sender.calls[1].ID)
	}
	deliveries, err = svc.Deliveries(ctx, "postEvents", 10, 0)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("deliveries after retry = %+v, %v", deliveries, err)
	}
	final := deliveries[0]
	if final.Status != StatusDelivered || final.Attempts != 2 || len(final.AttemptLog) != 2 || final.FinishedAt == nil {
		t.Errorf("after delivery = %+v", final)
	}
	if final.AttemptLog[0].Status != "retry" || final.AttemptLog[1].Status != "delivered" {
		t.Errorf("attempt log = %+v", final.AttemptLog)
	}
}

// A delivery that exhausted its attempts can be resent, and the resend is delivered.
func TestResendStartsAFreshCycle(t *testing.T) {
	pool, _ := scratchWebhookPool(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	results := make([]outbound.Result, 0, MaxAttempts+1)
	for i := 0; i < MaxAttempts; i++ {
		results = append(results, outbound.Result{Outcome: outbound.Retry, Status: 500, Reason: "the target answered 500"})
	}
	results = append(results, outbound.Result{Outcome: outbound.Delivered, Status: 204})
	sender := &fakeSender{queue: results}
	svc := New(Deps{
		Manifest: testManifest, Leader: fakeLeader{}, Sender: sender, Secret: testSecret,
		Now: func() time.Time { return now }, Jitter: func(d time.Duration) time.Duration { return d },
	})
	svc.Attach(NewStore(pool))
	foldInsert(t, svc, "0/20")
	for i := 0; i < MaxAttempts; i++ {
		svc.Step(ctx)
		now = now.Add(2 * time.Hour)
	}
	deliveries, err := svc.Deliveries(ctx, "postEvents", 10, 0)
	if err != nil || len(deliveries) != 1 || deliveries[0].Status != StatusFailed {
		t.Fatalf("exhausted delivery = %+v, %v", deliveries, err)
	}
	if _, err := svc.Resend(ctx, "postEvents", deliveries[0].ID); err != nil {
		t.Fatal(err)
	}
	svc.Step(ctx)
	deliveries, err = svc.Deliveries(ctx, "postEvents", 10, 0)
	if err != nil || len(deliveries) != 1 || deliveries[0].Status != StatusDelivered {
		t.Fatalf("resent delivery = %+v, %v", deliveries, err)
	}
}

// A save too large for one hand-over comes in several, and its changes are numbered through them, so
// two of its rows never share an event id and a hand-over read again adds nothing.
func TestALargeSavesHandOversNumberItsChanges(t *testing.T) {
	pool, _ := scratchWebhookPool(t)
	ctx := context.Background()
	svc := New(Deps{Manifest: testManifest, Leader: fakeLeader{}, Sender: &fakeSender{}, Secret: testSecret})
	svc.Attach(NewStore(pool))
	insert := changelog.WebhookChange{Schema: "public", Table: "posts", Op: "insert", Row: map[string]json.RawMessage{"id": json.RawMessage("1")}}
	for _, first := range []int{0, 2, 2} {
		txn := changelog.WebhookTxn{CommitLSN: "0/10", First: first, Changes: []changelog.WebhookChange{insert, insert}}
		if err := svc.Fold(ctx, []changelog.WebhookTxn{txn}); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, "select count(distinct event_id) from integrations.webhook_deliveries").Scan(&n); err != nil || n != 4 {
		t.Fatalf("%d deliveries for 4 rows, %v", n, err)
	}
}
