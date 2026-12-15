package siterebuild

import (
	"context"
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

// These run against a real Postgres named by SUPATYPE_TEST_DSN (a superuser). Each test gets a
// database of its own, with the integrations schema and the migrations applied.

func scratchPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("SUPATYPE_TEST_DSN")
	if dsn == "" {
		t.Skip("set SUPATYPE_TEST_DSN (a superuser) to run the site rebuild tests against Postgres")
	}
	name := fmt.Sprintf("st_siterebuild_%d", time.Now().UnixNano())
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
	prepareSchema(t, pool)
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

const ensureRoles = `do $$
declare r text;
begin
  foreach r in array array['anon', 'authenticated', 'service_role'] loop
    if not exists (select 1 from pg_roles where rolname = r) then
      execute format('create role %I nologin', r);
    end if;
  end loop;
end $$`

func prepareSchema(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, sql := range []string{ensureRoles, `create schema integrations`} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	set, err := store.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if err := serverdb.Migrate(ctx, pool, set); err != nil {
		t.Fatal(err)
	}
}

// fakeSender answers from a queue, then with its default, and remembers every delivery.
type fakeSender struct {
	mu      sync.Mutex
	queue   []outbound.Result
	deliver []outbound.Delivery
}

func (f *fakeSender) Send(_ context.Context, d outbound.Delivery) outbound.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deliver = append(f.deliver, d)
	if len(f.queue) == 0 {
		return outbound.Result{Outcome: outbound.Delivered, Status: 204}
	}
	res := f.queue[0]
	f.queue = f.queue[1:]
	return res
}

func (f *fakeSender) sent() []outbound.Delivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]outbound.Delivery(nil), f.deliver...)
}

func (f *fakeSender) answer(res ...outbound.Result) {
	f.mu.Lock()
	f.queue = append(f.queue, res...)
	f.mu.Unlock()
}

type fakeLease struct{}

func (fakeLease) Alive(context.Context) bool { return true }
func (fakeLease) Release(context.Context)    {}

type fakeLeader struct{}

func (fakeLeader) TryAcquire(context.Context) (schedules.Lease, error) { return fakeLease{}, nil }

// rig is a service on a scratch database with a clock the test moves.
type rig struct {
	t        *testing.T
	pool     *pgxpool.Pool
	dsn      string
	store    *Store
	svc      *Service
	sender   *fakeSender
	manifest *proxy.RouteManifest
	now      time.Time
}

func githubManifest() *proxy.RouteManifest {
	return &proxy.RouteManifest{
		Schema: "public",
		SiteRebuild: map[string]proxy.TableSiteRebuild{
			"posts":   {Model: "Post", Sites: proxy.AllSites()},
			"authors": {Model: "Author", Sites: proxy.AllSites()},
		},
		SiteRebuildTarget: &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildGitHub, Repo: "acme/site", Token: &proxy.EnvRef{Env: "T"}},
	}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	pool, dsn := scratchPool(t)
	r := &rig{t: t, pool: pool, dsn: dsn, store: NewStore(pool), sender: &fakeSender{}, manifest: githubManifest(),
		now: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	r.svc = r.newService()
	return r
}

// newService is a fresh process on the same database, as after a restart.
func (r *rig) newService() *Service {
	svc := New(Deps{
		Manifest: func() *proxy.RouteManifest { return r.manifest },
		Sender:   r.sender, Project: "abcd1234", Environment: "production",
		Leader: fakeLeader{}, Now: func() time.Time { return r.now },
	})
	svc.Attach(r.store)
	return svc
}

func (r *rig) advance(d time.Duration) { r.now = r.now.Add(d) }

func (r *rig) step() { r.svc.Step(context.Background()) }

var lsnCounter uint64 = 0x1000

// fold counts a transaction on the given tables at the next LSN.
func (r *rig) fold(tables map[string]changelog.OpCounts) string {
	r.t.Helper()
	lsnCounter += 0x10
	lsn := fmt.Sprintf("0/%X", lsnCounter)
	r.foldAt(lsn, tables)
	return lsn
}

func (r *rig) foldAt(lsn string, tables map[string]changelog.OpCounts) {
	r.t.Helper()
	txn := changelog.FoldTxn{CommitLSN: lsn, Tables: tables}
	if err := r.svc.Fold(context.Background(), []changelog.FoldTxn{txn}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) row(where string, args ...any) *Row {
	r.t.Helper()
	row, err := one(context.Background(), r.pool, where, args...)
	if err != nil {
		r.t.Fatal(err)
	}
	return row
}

func (r *rig) rows(status string) int {
	r.t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), `select count(*) from integrations.site_rebuilds where status = $1`, status).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func posts(n int) map[string]changelog.OpCounts {
	return map[string]changelog.OpCounts{"posts": {Insert: n}}
}

func limits(perHour int) *proxy.RouteLimits { return &proxy.RouteLimits{SiteRebuildsPerHour: perHour} }
