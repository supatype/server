package webhooks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
)

const (
	testDeliveryID = "11111111-1111-4111-8111-111111111111"
	otherUUID      = "22222222-2222-4222-8222-222222222222"
)

type deadLease struct{}

func (deadLease) Alive(context.Context) bool { return false }
func (deadLease) Release(context.Context)    {}

type errorLeader struct{ err error }

func (l errorLeader) TryAcquire(context.Context) (schedules.Lease, error) { return nil, l.err }

type cancellingSender struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	calls  int
}

func (s *cancellingSender) Send(context.Context, outbound.Delivery, string, []byte) outbound.Result {
	s.mu.Lock()
	s.calls++
	cancel := s.cancel
	s.mu.Unlock()
	cancel()
	return outbound.Result{Outcome: outbound.Delivered, Status: 204}
}

func (s *cancellingSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type closingSender struct{ pool *pgxpool.Pool }

func (s closingSender) Send(context.Context, outbound.Delivery, string, []byte) outbound.Result {
	s.pool.Close()
	return outbound.Result{Outcome: outbound.Delivered, Status: 204}
}

type failingRow struct{}

func (failingRow) Scan(...any) error { return errors.New("scan failed") }

func clockSequence(times ...time.Time) func() time.Time {
	i := 0
	return func() time.Time {
		if i >= len(times) {
			return times[len(times)-1]
		}
		out := times[i]
		i++
		return out
	}
}

func validSecret() string {
	return "whsec_" + base64.StdEncoding.EncodeToString([]byte("test-signing-secret"))
}

func TestServiceDefaultsAndNoDSN(t *testing.T) {
	svc := New(Deps{})
	if m := svc.manifest(); m == nil || m.Schema != "public" {
		t.Fatalf("default manifest = %+v", m)
	}
	if svc.deps.Now == nil || svc.deps.Tick != DefaultTick || svc.deps.Secret == nil || svc.deps.Jitter == nil {
		t.Fatalf("New did not fill defaults: %+v", svc.deps)
	}
	if svc.Ready() {
		t.Error("a new service must not be ready")
	}
	if got := svc.Watching(); len(got) != 0 {
		t.Errorf("a starting service with no manifest watches %+v", got)
	}
	svc.off("no database DSN")
	if got := svc.Watching(); got != nil {
		t.Errorf("an off service still watches %+v", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if svc.open(ctx) {
		t.Error("open with no DSN must return false")
	}
	New(Deps{}).Run(ctx)

	jittered := jittered(10 * time.Second)
	if jittered < 8*time.Second || jittered > 12*time.Second {
		t.Errorf("jittered(10s) = %s, want within plus or minus 20 percent", jittered)
	}
}

func TestListingAndFoldHelpers(t *testing.T) {
	if got := New(Deps{}).Listing(); got.Webhooks == nil || len(got.Webhooks) != 0 {
		t.Errorf("empty listing = %+v", got)
	}
	manifest := &proxy.RouteManifest{Webhooks: proxy.Webhooks{
		"posts": {
			"zLast":  {Model: "Post", Events: []string{"create", "update"}, URL: proxy.WebhookURL{URL: "https://example.com/z"}, Secret: proxy.EnvRef{Env: "Z_SECRET"}},
			"aFirst": {Model: "Post", URL: proxy.WebhookURL{Env: "A_URL"}, Secret: proxy.EnvRef{Env: "A_SECRET"}},
		},
		"orders": {
			"mMid": {Model: "Order", Events: []string{}, URL: proxy.WebhookURL{URL: "https://example.com/m"}, Secret: proxy.EnvRef{Env: "M_SECRET"}},
		},
	}}
	got := New(Deps{Manifest: func() *proxy.RouteManifest { return manifest }}).Listing()
	if len(got.Webhooks) != 3 {
		t.Fatalf("listing = %+v, want 3 webhooks", got)
	}
	if got.Webhooks[0].Name != "aFirst" || got.Webhooks[1].Name != "mMid" || got.Webhooks[2].Name != "zLast" {
		t.Errorf("listing order = %+v", got.Webhooks)
	}
	first := got.Webhooks[0]
	if first.URL != "" || first.URLFromEnv != "A_URL" || first.SecretFromEnv != "A_SECRET" || first.Events == nil || len(first.Events) != 0 {
		t.Errorf("env webhook info = %+v", first)
	}
	if mid := got.Webhooks[1]; mid.Events == nil || len(mid.Events) != 0 || mid.Model != "Order" {
		t.Errorf("webhook with empty events = %+v", mid)
	}
	if last := got.Webhooks[2]; last.URL != "https://example.com/z" || len(last.Events) != 2 {
		t.Errorf("literal webhook info = %+v", last)
	}

	for op, want := range map[string]string{"insert": EventCreate, "update": EventUpdate, "delete": EventDelete} {
		if event, ok := eventFor(op); !ok || event != want {
			t.Errorf("eventFor(%q) = %q, %v, want %q", op, event, ok, want)
		}
	}
	if event, ok := eventFor("truncate"); ok || event != "" {
		t.Errorf("eventFor(truncate) = %q, %v, want false", event, ok)
	}

	gotChanged := changedFields(
		map[string]json.RawMessage{"same": json.RawMessage(` 1 `), "changed": json.RawMessage(`"new"`), "removed": json.RawMessage(`2`), "added": json.RawMessage(` 3`)},
		map[string]json.RawMessage{"same": json.RawMessage(`1`), "changed": json.RawMessage(`"old"`), "removed": json.RawMessage(` 2 `)},
	)
	if len(gotChanged) != 2 || gotChanged[0] != "added" || gotChanged[1] != "changed" {
		t.Errorf("changedFields = %v, want [added changed]", gotChanged)
	}
	if empty := changedFields(nil, nil); empty == nil || len(empty) != 0 {
		t.Errorf("changedFields(nil, nil) = %#v, want an empty slice", empty)
	}

	if _, err := encodePayload(map[string]any{"bad": make(chan int)}); err == nil {
		t.Error("encodePayload accepted a channel")
	}
}

func TestTargetAndWaitAfterAndOutboundSender(t *testing.T) {
	manifest := &proxy.RouteManifest{Webhooks: proxy.Webhooks{"t": {
		"missingURLEnv": {Model: "M", Events: []string{"create"}, URL: proxy.WebhookURL{Env: "NO_SUCH_URL"}, Secret: proxy.EnvRef{Env: "SECRET_GOOD"}},
		"blankURLEnv":   {Model: "M", Events: []string{"create"}, URL: proxy.WebhookURL{Env: "BLANK_URL"}, Secret: proxy.EnvRef{Env: "SECRET_GOOD"}},
		"noSecret":      {Model: "M", Events: []string{"create"}, URL: proxy.WebhookURL{URL: "https://example.com/hook"}, Secret: proxy.EnvRef{}},
		"missingSecret": {Model: "M", Events: []string{"create"}, URL: proxy.WebhookURL{URL: "https://example.com/hook"}, Secret: proxy.EnvRef{Env: "NO_SUCH_SECRET"}},
		"blankSecret":   {Model: "M", Events: []string{"create"}, URL: proxy.WebhookURL{URL: "https://example.com/hook"}, Secret: proxy.EnvRef{Env: "SECRET_BLANK"}},
		"badSecret":     {Model: "M", Events: []string{"create"}, URL: proxy.WebhookURL{URL: "https://example.com/hook"}, Secret: proxy.EnvRef{Env: "SECRET_BAD"}},
		"goodEnv":       {Model: "M", Events: []string{"create"}, URL: proxy.WebhookURL{Env: "HOOK_URL_GOOD"}, Secret: proxy.EnvRef{Env: "SECRET_GOOD"}},
		"literalGood":   {Model: "M", Events: []string{"create"}, URL: proxy.WebhookURL{URL: "https://example.com/literal"}, Secret: proxy.EnvRef{Env: "SECRET_GOOD"}},
	}}}
	values := map[string]string{
		"BLANK_URL":     "   ",
		"HOOK_URL_GOOD": "  https://example.com/env-hook  ",
		"SECRET_GOOD":   validSecret(),
		"SECRET_BLANK":  "   ",
		"SECRET_BAD":    "not-a-whsec-secret",
	}
	svc := New(Deps{
		Manifest: func() *proxy.RouteManifest { return manifest },
		Secret: func(name string) (string, bool) {
			v, ok := values[name]
			return v, ok
		},
		Jitter: func(d time.Duration) time.Duration { return d },
	})
	for name, want := range map[string]string{
		"ghost":         "no longer declared",
		"missingURLEnv": "NO_SUCH_URL",
		"blankURLEnv":   "BLANK_URL",
		"noSecret":      "names no signing secret",
		"missingSecret": "NO_SUCH_SECRET",
		"blankSecret":   "SECRET_BLANK",
		"badSecret":     "secret",
	} {
		res, address, key, ok := svc.target(name)
		if ok || address != "" || key != nil || !strings.Contains(res.Reason, want) || res.Outcome != outbound.Final {
			t.Errorf("target(%q) = %+v, %q, %d bytes, %v, want final with %q", name, res, address, len(key), ok, want)
		}
	}
	if res, address, key, ok := svc.target("goodEnv"); !ok || res.Outcome != "" || address != "https://example.com/env-hook" || len(key) == 0 {
		t.Errorf("target(goodEnv) = %+v, %q, %d bytes, %v", res, address, len(key), ok)
	}
	if _, address, key, ok := svc.target("literalGood"); !ok || address != "https://example.com/literal" || len(key) == 0 {
		t.Errorf("target(literalGood) = %q, %d bytes, %v", address, len(key), ok)
	}

	if got := svc.waitAfter(-1, 0); got != 30*time.Second {
		t.Errorf("waitAfter(-1, 0) = %s, want 30s", got)
	}
	if got := svc.waitAfter(99, 0); got != time.Hour {
		t.Errorf("waitAfter(99, 0) = %s, want 1h", got)
	}
	if got := svc.waitAfter(1, 5*time.Second); got != 30*time.Second {
		t.Errorf("waitAfter(1, 5s) = %s, want the 30s backoff", got)
	}
	if got := svc.waitAfter(1, time.Minute); got != time.Minute {
		t.Errorf("waitAfter(1, 1m) = %s, want Retry-After", got)
	}
	if got := svc.waitAfter(1, outbound.MaxRetryAfter+time.Minute); got != outbound.MaxRetryAfter {
		t.Errorf("waitAfter(1, over max) = %s, want the capped Retry-After", got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	sender := OutboundSender{Webhook: &outbound.SignedWebhook{AllowPrivate: true, Client: srv.Client()}}
	res := sender.Send(context.Background(), outbound.Delivery{ID: "d1", Event: "create", Body: []byte(`{}`)}, srv.URL+"/hook", []byte("signing-key"))
	if res.Outcome != outbound.Delivered || res.Status != http.StatusNoContent {
		t.Errorf("OutboundSender.Send = %+v, want delivered 204", res)
	}
}

func TestFoldEnqueuesDeclaredEventsAndPayloads(t *testing.T) {
	pool, _ := scratchWebhookPool(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	manifest := &proxy.RouteManifest{Webhooks: proxy.Webhooks{
		"posts": {
			"zOnlyCreate": {Model: "Post", Events: []string{"create"}, URL: proxy.WebhookURL{URL: "https://example.com/z"}, Secret: proxy.EnvRef{Env: "POST_WEBHOOK_SECRET"}},
			"aAll":        {Model: "Post", Events: []string{"create", "update", "delete"}, URL: proxy.WebhookURL{URL: "https://example.com/a"}, Secret: proxy.EnvRef{Env: "POST_WEBHOOK_SECRET"}},
		},
	}}
	svc := New(Deps{
		Manifest: func() *proxy.RouteManifest { return manifest },
		Now:      func() time.Time { return now },
	})
	svc.Attach(NewStore(pool))
	txns := []changelog.WebhookTxn{
		{CommitLSN: "0/10", Changes: []changelog.WebhookChange{
			{Schema: "public", Table: "comments", Op: "insert", Row: map[string]json.RawMessage{"id": json.RawMessage(`9`)}},
			{Schema: "public", Table: "posts", Op: "truncate"},
			{Schema: "public", Table: "posts", Op: "update",
				Row: map[string]json.RawMessage{"id": json.RawMessage(`1`), "title": json.RawMessage(`"new"`)},
				Old: map[string]json.RawMessage{"id": json.RawMessage(`1`), "title": json.RawMessage(`"old"`)}},
		}},
		{CommitLSN: "0/20", Changes: []changelog.WebhookChange{
			{Schema: "public", Table: "posts", Op: "delete", Old: map[string]json.RawMessage{"id": json.RawMessage(`2`)}},
			{Schema: "public", Table: "posts", Op: "insert", Row: map[string]json.RawMessage{"id": json.RawMessage(`3`)}},
		}},
	}
	if err := svc.Fold(ctx, txns); err != nil {
		t.Fatal(err)
	}

	all, err := svc.Deliveries(ctx, "aAll", 10, 0)
	if err != nil || len(all) != 3 {
		t.Fatalf("aAll deliveries = %+v, %v, want update, delete and insert", all, err)
	}
	byEvent := map[string]Delivery{}
	for _, d := range all {
		byEvent[d.Event] = d
	}
	update := byEvent[EventUpdate]
	if update.ID == "" || update.Model != "Post" || update.Table != "posts" || update.Status != StatusPending || update.AttemptLog == nil {
		t.Errorf("update delivery = %+v", update)
	}
	var payload map[string]any
	if err := json.Unmarshal(update.Payload, &payload); err != nil {
		t.Fatalf("update payload %s: %v", update.Payload, err)
	}
	if payload["event"] != EventUpdate || payload["object"] != "webhook_delivery" || payload["delivery_id"] != update.ID || payload["id"] != update.ID ||
		payload["model"] != "Post" || payload["table"] != "posts" || payload["webhook"] != "aAll" || payload["commit_lsn"] != "0/10" {
		t.Errorf("update payload identity = %+v", payload)
	}
	if fields, ok := payload["changed_fields"].([]any); !ok || len(fields) != 1 || fields[0] != "title" {
		t.Errorf("update payload changed_fields = %#v, want [title]", payload["changed_fields"])
	}
	if record, ok := payload["record"].(map[string]any); !ok || record["title"] != "new" {
		t.Errorf("update payload record = %#v", payload["record"])
	}
	if old, ok := payload["old_record"].(map[string]any); !ok || old["title"] != "old" {
		t.Errorf("update payload old_record = %#v", payload["old_record"])
	}
	if payload["occurred_at"] != now.Format(time.RFC3339Nano) {
		t.Errorf("update payload occurred_at = %v, want %s", payload["occurred_at"], now.Format(time.RFC3339Nano))
	}

	deletePayload := map[string]any{}
	if err := json.Unmarshal(byEvent[EventDelete].Payload, &deletePayload); err != nil {
		t.Fatal(err)
	}
	if _, hasRecord := deletePayload["record"]; hasRecord {
		t.Errorf("delete payload carries a new record: %v", deletePayload)
	}
	if old, ok := deletePayload["old_record"].(map[string]any); !ok || old["id"] != float64(2) {
		t.Errorf("delete payload old_record = %#v", deletePayload["old_record"])
	}
	insertPayload := map[string]any{}
	if err := json.Unmarshal(byEvent[EventCreate].Payload, &insertPayload); err != nil {
		t.Fatal(err)
	}
	if _, hasOld := insertPayload["old_record"]; hasOld {
		t.Errorf("insert payload carries an old record: %v", insertPayload)
	}
	if record, ok := insertPayload["record"].(map[string]any); !ok || record["id"] != float64(3) {
		t.Errorf("insert payload record = %#v", insertPayload["record"])
	}

	onlyCreate, err := svc.Deliveries(ctx, "zOnlyCreate", 10, 0)
	if err != nil || len(onlyCreate) != 1 || onlyCreate[0].Event != EventCreate {
		t.Fatalf("zOnlyCreate deliveries = %+v, %v, want one create", onlyCreate, err)
	}
}

func TestFoldRefusesBeforeReadyAndSkipsWhenOffOrEmpty(t *testing.T) {
	ctx := context.Background()
	svc := New(Deps{Manifest: testManifest})
	if err := svc.Fold(ctx, nil); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Fold before ready = %v, want ErrNotReady", err)
	}
	svc.off("no database DSN")
	if err := svc.Fold(ctx, nil); err != nil {
		t.Fatalf("Fold when off = %v, want nil", err)
	}

	pool, _ := scratchWebhookPool(t)
	empty := New(Deps{Manifest: func() *proxy.RouteManifest { return &proxy.RouteManifest{} }})
	empty.Attach(NewStore(pool))
	txn := changelog.WebhookTxn{CommitLSN: "0/10", Changes: []changelog.WebhookChange{{Schema: "public", Table: "posts", Op: "insert"}}}
	if err := empty.Fold(ctx, []changelog.WebhookTxn{txn}); err != nil {
		t.Fatalf("Fold without declared webhooks = %v, want nil", err)
	}
	withManifest := New(Deps{Manifest: testManifest, Now: time.Now})
	withManifest.Attach(NewStore(pool))
	if err := withManifest.Fold(ctx, nil); err != nil {
		t.Fatalf("Fold with no transactions = %v, want nil", err)
	}
}

func TestFoldReturnsInsertError(t *testing.T) {
	pool, _ := scratchWebhookPool(t)
	store := NewStore(pool)
	pool.Close()
	svc := New(Deps{Manifest: testManifest, Now: time.Now})
	svc.Attach(store)
	txn := changelog.WebhookTxn{CommitLSN: "0/10", Changes: []changelog.WebhookChange{{Schema: "public", Table: "posts", Op: "insert"}}}
	if err := svc.Fold(context.Background(), []changelog.WebhookTxn{txn}); err == nil || !strings.Contains(err.Error(), "insert deliveries") {
		t.Fatalf("Fold with a closed store = %v, want an insert error", err)
	}
}

func TestRetentionDaysFollowsPlanThenDefault(t *testing.T) {
	if got := New(Deps{}).retentionDays(); got != 30 {
		t.Errorf("default retention = %d, want 30", got)
	}
	if got := New(Deps{DefaultRetentionDays: 14}).retentionDays(); got != 14 {
		t.Errorf("server default retention = %d, want 14", got)
	}
	withPlan := New(Deps{
		DefaultRetentionDays: 14,
		Manifest: func() *proxy.RouteManifest {
			return &proxy.RouteManifest{Limits: &proxy.RouteLimits{WebhookDeliveryRetentionDays: 7}}
		},
	})
	if got := withPlan.retentionDays(); got != 7 {
		t.Errorf("plan retention = %d, want 7", got)
	}
	withZeroPlan := New(Deps{
		DefaultRetentionDays: 14,
		Manifest: func() *proxy.RouteManifest {
			return &proxy.RouteManifest{Limits: &proxy.RouteLimits{}}
		},
	})
	if got := withZeroPlan.retentionDays(); got != 14 {
		t.Errorf("zero plan retention fell to %d, want 14", got)
	}
}

func TestOpenLeadStopAndPgLeaderEdges(t *testing.T) {
	ctx := context.Background()
	New(Deps{}).stop()
	leased := New(Deps{})
	leased.lease = fakeLease{}
	leased.stop()
	if leased.lease != nil {
		t.Error("stop did not release and clear the lease")
	}

	if New(Deps{}).lead(ctx) {
		t.Error("lead without a leader must be false")
	}
	errSvc := New(Deps{Leader: errorLeader{err: errors.New("the lock table is away")}})
	if errSvc.lead(ctx) {
		t.Error("lead must be false when TryAcquire fails")
	}
	dead := New(Deps{Leader: fakeLeader{}})
	dead.lease = deadLease{}
	if !dead.lead(ctx) {
		t.Error("lead must take a new lease after a dead one")
	}

	pool, dsn := scratchWebhookPool(t)
	ready := New(Deps{Manifest: testManifest, Leader: fakeLeader{}})
	ready.Attach(NewStore(pool))
	if !ready.open(ctx) {
		t.Error("open with an attached store must return true")
	}
	if got := ready.Watching(); len(got) == 0 {
		t.Error("a ready service must watch its manifest's webhook tables")
	}

	opened := New(Deps{DSN: dsn, Leader: fakeLeader{}, Manifest: testManifest})
	if !opened.open(ctx) {
		t.Fatal("open with a DSN must return true")
	}
	if st, _ := opened.ready(); st != nil {
		st.Close()
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if New(Deps{DSN: "postgres://unused"}).open(cancelled) {
		t.Error("open with an already cancelled context must return false")
	}

	retryCtx, stopRetry := context.WithCancel(ctx)
	go func() {
		time.Sleep(30 * time.Millisecond)
		stopRetry()
	}()
	if New(Deps{DSN: "postgres://nobody:x@127.0.0.1:1/none?connect_timeout=1"}).open(retryCtx) {
		t.Error("open against an unreachable database must return false at shutdown")
	}

	if _, err := pgLeader("postgres://[::1"); err == nil {
		t.Error("pgLeader accepted an invalid DSN")
	}
}

func TestRunOpensStoreSendsDueDeliveryAndReleasesTheLease(t *testing.T) {
	pool, dsn := scratchWebhookPool(t)
	ctx := context.Background()
	seedStore := NewStore(pool)
	if err := seedStore.Insert(ctx, []DeliverySeed{{
		ID: testDeliveryID, EventID: "evt-run", Webhook: "postEvents", Model: "Post", Table: "posts",
		Event: EventCreate, Payload: json.RawMessage(`{"ok":true}`), OccurredAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{}
	svc := New(Deps{
		DSN: dsn, Manifest: testManifest, Sender: sender, Secret: testSecret,
		Now: time.Now, Tick: 10 * time.Millisecond,
		Jitter: func(d time.Duration) time.Duration { return d },
	})
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		svc.Run(runCtx)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && sender.count() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if sender.count() == 0 {
		t.Fatal("Run did not send the seeded due delivery")
	}
	if st, _ := svc.ready(); st != nil {
		st.Close()
	}
}

func TestStepAndAttemptErrorBranches(t *testing.T) {
	ctx := context.Background()
	New(Deps{Sender: &fakeSender{}, Leader: fakeLeader{}}).Step(ctx)

	pool, _ := scratchWebhookPool(t)
	svc := New(Deps{Manifest: testManifest, Leader: fakeLeader{}, Sender: &fakeSender{}, Now: time.Now})
	svc.Attach(NewStore(pool))
	svc.deps.Sender = nil
	svc.Step(ctx)

	leaderErr := New(Deps{Manifest: testManifest, Leader: errorLeader{err: errors.New("no lock")}, Sender: &fakeSender{}})
	leaderErr.Attach(NewStore(pool))
	leaderErr.Step(ctx)

	closedPool, _ := scratchWebhookPool(t)
	closedStore := NewStore(closedPool)
	closedPool.Close()
	broken := New(Deps{Manifest: testManifest, Leader: fakeLeader{}, Sender: &fakeSender{}, Now: time.Now})
	broken.Attach(closedStore)
	broken.Step(ctx)
	broken.attempt(ctx, closedStore, &Delivery{ID: testDeliveryID, Webhook: "postEvents", Event: EventCreate, Payload: json.RawMessage(`{}`)})

	duePool, _ := scratchWebhookPool(t)
	dueStore := NewStore(duePool)
	for i, id := range []string{testDeliveryID, otherUUID} {
		if err := dueStore.Insert(ctx, []DeliverySeed{{
			ID: id, EventID: "evt-due-" + string(rune('a'+i)), Webhook: "postEvents", Model: "Post", Table: "posts",
			Event: EventCreate, Payload: json.RawMessage(`{"ok":true}`), OccurredAt: time.Now().UTC(),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelling := &cancellingSender{cancel: cancel}
	cancelSvc := New(Deps{Manifest: testManifest, Leader: fakeLeader{}, Sender: cancelling, Secret: testSecret, Now: time.Now})
	cancelSvc.Attach(dueStore)
	cancelSvc.Step(cancelCtx)
	if cancelling.count() != 1 {
		t.Errorf("cancelled Step sent %d deliveries, want only the first", cancelling.count())
	}

	finishPool, _ := scratchWebhookPool(t)
	finishStore := NewStore(finishPool)
	if err := finishStore.Insert(ctx, []DeliverySeed{{
		ID: testDeliveryID, EventID: "evt-finish", Webhook: "postEvents", Model: "Post", Table: "posts",
		Event: EventCreate, Payload: json.RawMessage(`{"ok":true}`), OccurredAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}
	finishSvc := New(Deps{Manifest: testManifest, Sender: closingSender{pool: finishPool}, Secret: testSecret, Now: time.Now})
	finishSvc.attempt(ctx, finishStore, &Delivery{ID: testDeliveryID, Webhook: "postEvents", Event: EventCreate, Payload: json.RawMessage(`{"ok":true}`)})

	clockPool, _ := scratchWebhookPool(t)
	clockStore := NewStore(clockPool)
	if err := clockStore.Insert(ctx, []DeliverySeed{{
		ID: testDeliveryID, EventID: "evt-clock", Webhook: "postEvents", Model: "Post", Table: "posts",
		Event: EventCreate, Payload: json.RawMessage(`{"ok":true}`), OccurredAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clockSvc := New(Deps{
		Manifest: testManifest,
		Sender:   &fakeSender{queue: []outbound.Result{{Outcome: outbound.Final}}},
		Secret:   testSecret,
		Now:      clockSequence(t0, t0, t0.Add(-time.Second)),
	})
	clockSvc.attempt(ctx, clockStore, &Delivery{ID: testDeliveryID, Webhook: "postEvents", Event: EventCreate, Payload: json.RawMessage(`{"ok":true}`)})
	deliveries, err := clockStore.ListDeliveries(ctx, "postEvents", 10, 0)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("deliveries after negative clock = %+v, %v", deliveries, err)
	}
	last := deliveries[0]
	if last.Status != StatusFailed || last.Error != "the target refused the request" || len(last.AttemptLog) != 1 || last.AttemptLog[0].DurationMs != 0 {
		t.Errorf("failed delivery = %+v", last)
	}
}

func TestHTTPHandlerAnswersEachWay(t *testing.T) {
	pool, _ := scratchWebhookPool(t)
	ctx := context.Background()
	store := NewStore(pool)
	if err := store.Insert(ctx, []DeliverySeed{{
		ID: testDeliveryID, EventID: "evt-http", Webhook: "postEvents", Model: "Post", Table: "posts",
		Event: EventCreate, Payload: json.RawMessage(`{"ok":true}`), OccurredAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}
	svc := New(Deps{Manifest: testManifest, Now: time.Now})
	svc.Attach(store)

	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"postEvents"`) {
		t.Errorf("GET / = %d %q", rec.Code, rec.Body.String())
	}

	for _, path := range []string{
		"/postEvents/deliveries?limit=10&before=5",
		"/postEvents/deliveries?limit=bad&before=-2",
		"/postEvents/deliveries",
	} {
		rec = httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), testDeliveryID) {
			t.Errorf("GET %s = %d %q", path, rec.Code, rec.Body.String())
		}
	}

	rec = httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/postEvents/deliveries/not-a-uuid/resend", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("resend of an invalid id = %d, want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/postEvents/deliveries/"+otherUUID+"/resend", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("resend of an unknown id = %d, want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/postEvents/deliveries/"+testDeliveryID+"/resend", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"delivery"`) {
		t.Errorf("resend = %d %q", rec.Code, rec.Body.String())
	}

	off := New(Deps{Manifest: testManifest})
	rec = httptest.NewRecorder()
	off.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/postEvents/deliveries", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("deliveries when off = %d, want 503", rec.Code)
	}
	rec = httptest.NewRecorder()
	off.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/postEvents/deliveries/"+testDeliveryID+"/resend", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("resend when off = %d, want 503", rec.Code)
	}

	closedPool, _ := scratchWebhookPool(t)
	closedStore := NewStore(closedPool)
	closedPool.Close()
	broken := New(Deps{Manifest: testManifest})
	broken.Attach(closedStore)
	rec = httptest.NewRecorder()
	broken.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/postEvents/deliveries", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("deliveries with a closed store = %d, want 500", rec.Code)
	}
	rec = httptest.NewRecorder()
	broken.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/postEvents/deliveries/"+testDeliveryID+"/resend", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("resend with a closed store = %d, want 500", rec.Code)
	}

	if _, err := off.Deliveries(ctx, "postEvents", 0, 0); !errors.Is(err, ErrOff) {
		t.Errorf("Deliveries when off = %v, want ErrOff", err)
	}
	if _, err := off.Resend(ctx, "postEvents", testDeliveryID); !errors.Is(err, ErrOff) {
		t.Errorf("Resend when off = %v, want ErrOff", err)
	}
	if _, err := svc.Deliveries(ctx, "postEvents", 0, 0); err != nil {
		t.Errorf("Deliveries with limit 0 = %v, want nil", err)
	}
	if _, err := svc.Deliveries(ctx, "postEvents", 500, 0); err != nil {
		t.Errorf("Deliveries with limit 500 = %v, want nil", err)
	}
}

func TestStoreErrorBranchesAndEmptyPaths(t *testing.T) {
	pool, dsn := scratchWebhookPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	opened, err := OpenStore(ctx, dsn)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	opened.Close()
	if _, err := OpenStore(ctx, ""); err == nil {
		t.Error("OpenStore with no DSN succeeded")
	}
	var nilStore *Store
	nilStore.Close()
	NewStore(nil).Close()

	store := NewStore(pool)
	if err := store.Insert(ctx, nil); err != nil {
		t.Errorf("Insert of no seeds = %v", err)
	}
	if err := store.Insert(ctx, []DeliverySeed{{
		ID: otherUUID, EventID: "evt-empty-attempts", Webhook: "emptyResend", Model: "Post", Table: "posts",
		Event: EventCreate, Payload: json.RawMessage(`{}`), OccurredAt: now,
	}}); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListDeliveries(ctx, "emptyResend", 10, 0)
	if err != nil || len(page) != 1 || page[0].AttemptLog == nil {
		t.Fatalf("ListDeliveries with no attempts = %+v, %v", page, err)
	}
	resent, err := store.Resend(ctx, "emptyResend", otherUUID, now)
	if err != nil || resent.AttemptLog == nil || len(resent.AttemptLog) != 0 {
		t.Fatalf("Resend of a delivery with no attempts = %+v, %v", resent, err)
	}
	if _, err := store.Resend(ctx, "otherWebhook", otherUUID, now); !errors.Is(err, ErrNotFound) {
		t.Errorf("Resend of the wrong webhook = %v, want ErrNotFound", err)
	}
	if empty, err := store.ListDeliveries(ctx, "noSuchWebhook", 10, 0); err != nil || empty == nil || len(empty) != 0 {
		t.Errorf("ListDeliveries of an empty webhook = %#v, %v", empty, err)
	}
	if _, err := scanDelivery(failingRow{}); err == nil {
		t.Error("scanDelivery accepted a failing row")
	}

	closedPool, _ := scratchWebhookPool(t)
	closed := NewStore(closedPool)
	closedPool.Close()
	seed := DeliverySeed{ID: testDeliveryID, EventID: "evt-closed", Webhook: "postEvents", Model: "Post", Table: "posts", Event: EventCreate, Payload: json.RawMessage(`{}`), OccurredAt: now}
	if err := closed.Insert(ctx, []DeliverySeed{seed}); err == nil {
		t.Error("Insert on a closed pool succeeded")
	}
	if _, err := closed.Due(ctx, now, 10); err == nil {
		t.Error("Due on a closed pool succeeded")
	}
	if _, _, err := closed.Claim(ctx, testDeliveryID, now); err == nil {
		t.Error("Claim on a closed pool succeeded")
	}
	if err := closed.FinishAttempt(ctx, testDeliveryID, 1, "delivered", outbound.Result{Outcome: outbound.Delivered, Status: 204}, now, now, 0, nil); err == nil {
		t.Error("FinishAttempt on a closed pool succeeded")
	}
	if _, err := closed.Resend(ctx, "postEvents", testDeliveryID, now); err == nil {
		t.Error("Resend on a closed pool succeeded")
	}
	if _, err := closed.ListDeliveries(ctx, "postEvents", 10, 0); err == nil {
		t.Error("ListDeliveries on a closed pool succeeded")
	}
	if _, err := closed.attemptsFor(ctx, []string{testDeliveryID}); err == nil {
		t.Error("attemptsFor on a closed pool succeeded")
	}
	if err := closed.Prune(ctx, now); err == nil {
		t.Error("Prune on a closed pool succeeded")
	}
}

func TestStoreReportsMissingTables(t *testing.T) {
	pool, _ := scratchWebhookPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	store := NewStore(pool)
	if err := store.Insert(ctx, []DeliverySeed{{
		ID: testDeliveryID, EventID: "evt-drop", Webhook: "postEvents", Model: "Post", Table: "posts",
		Event: EventCreate, Payload: json.RawMessage(`{}`), OccurredAt: now,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DROP TABLE integrations.webhook_delivery_attempts`); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishAttempt(ctx, testDeliveryID, 1, "delivered", outbound.Result{Outcome: outbound.Delivered, Status: 204}, now, now, 0, nil); err == nil {
		t.Error("FinishAttempt succeeded with no attempts table")
	}
	if _, err := store.Resend(ctx, "postEvents", testDeliveryID, now); err == nil {
		t.Error("Resend succeeded with no attempts table")
	}
	if _, err := store.ListDeliveries(ctx, "postEvents", 10, 0); err == nil {
		t.Error("ListDeliveries succeeded with no attempts table")
	}
	if _, err := pool.Exec(ctx, `DROP TABLE integrations.webhook_deliveries`); err != nil {
		t.Fatal(err)
	}
	if err := store.Insert(ctx, []DeliverySeed{{
		ID: otherUUID, EventID: "evt-gone", Webhook: "postEvents", Model: "Post", Table: "posts",
		Event: EventCreate, Payload: json.RawMessage(`{}`), OccurredAt: now,
	}}); err == nil {
		t.Error("Insert succeeded with no deliveries table")
	}
}

func TestOpenStoreReportsMissingSchema(t *testing.T) {
	dsn := os.Getenv("SUPATYPE_TEST_DSN")
	if dsn == "" {
		t.Skip("set SUPATYPE_TEST_DSN to run the webhook store test against Postgres")
	}
	name := fmt.Sprintf("st_webhooks_noschema_%d", time.Now().UnixNano())
	adminExec(t, dsn, "CREATE DATABASE "+name)
	t.Cleanup(func() { adminExec(t, dsn, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	st, err := OpenStore(context.Background(), u.String())
	if err == nil {
		st.Close()
		t.Fatal("OpenStore succeeded in a database without the integrations schema")
	}
}
