package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/restcache"
	"github.com/supatype/server/internal/restcache/invalidationtest"
	"github.com/supatype/server/internal/txwrite"
)

// These run against a Postgres from the supatype image, in Docker only (never a Postgres on the host),
// gated by the same variables as internal/txwrite's live tests:
//
//	SUPATYPE_LIVE_TXWRITE_ADMIN_DSN   a superuser, to build the schema
//	SUPATYPE_LIVE_TXWRITE_DATA_DSN    supatype_mcp_data, a member of authenticated only
const (
	envLiveAdmin = "SUPATYPE_LIVE_TXWRITE_ADMIN_DSN"
	envLiveData  = "SUPATYPE_LIVE_TXWRITE_DATA_DSN"
	aliceUser    = "00000000-0000-0000-0000-00000000000a"
)

var liveSeq atomic.Int64

// liveDB is one test's schema in the supatype Postgres image and a rig whose app MCP routes run on a real
// transaction path.
type liveDB struct {
	t      *testing.T
	admin  *pgxpool.Pool
	schema string
	rig    *appRig
}

// newLiveDB builds a fresh schema named from prefix with the tables the statements of tables create,
// and serves the manifest built for that schema.
func newLiveDB(t *testing.T, prefix string, tables func(schema string) []string, manifest func(schema string) *proxy.RouteManifest) *liveDB {
	t.Helper()
	adminDSN, dataDSN := os.Getenv(envLiveAdmin), os.Getenv(envLiveData)
	if adminDSN == "" || dataDSN == "" {
		t.Skip("set " + envLiveAdmin + " and " + envLiveData + " to run against the supatype Postgres image")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	l := &liveDB{t: t, admin: admin, schema: fmt.Sprintf("%s_%d_%d", prefix, time.Now().UnixNano()%1_000_000, liveSeq.Add(1))}
	l.exec(`create schema if not exists auth`,
		`create or replace function auth.uid() returns uuid language sql stable as
		   $$ select nullif(nullif(current_setting('request.jwt.claims', true), '')::jsonb ->> 'sub', '')::uuid $$`,
		`grant usage on schema auth to anon, authenticated, service_role`,
		`grant execute on function auth.uid() to anon, authenticated, service_role`,
		`create schema `+l.schema,
		`grant usage on schema `+l.schema+` to authenticated`)
	t.Cleanup(func() { l.exec(`drop schema if exists ` + l.schema + ` cascade`) })
	l.exec(tables(l.schema)...)

	pool, err := txwrite.OpenPool(ctx, dataDSN, 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	l.rig = newAppRigWith(t, manifest(l.schema), withTx(txwrite.New(txwrite.Config{Pool: pool})))
	return l
}

func newLiveBulk(t *testing.T) *liveDB {
	return newLiveDB(t, "gwb", func(s string) []string {
		return []string{
			fmt.Sprintf(`create table %s.task (
			id uuid primary key default gen_random_uuid(), external_id text not null unique,
			owner uuid not null default auth.uid(), title text, status text not null default 'open',
			created_at timestamptz not null default now())`, s),
			fmt.Sprintf(`alter table %s.task enable row level security`, s),
			fmt.Sprintf(`create policy r on %s.task for select using (owner = auth.uid())`, s),
			fmt.Sprintf(`create policy i on %s.task for insert with check (owner = auth.uid())`, s),
			fmt.Sprintf(`create policy u on %s.task for update using (owner = auth.uid()) with check (owner = auth.uid())`, s),
			fmt.Sprintf(`grant select, insert, update on %s.task to authenticated`, s),
		}
	}, bulkManifest)
}

func (l *liveDB) exec(stmts ...string) {
	l.t.Helper()
	for _, s := range stmts {
		if _, err := l.admin.Exec(context.Background(), s); err != nil {
			l.t.Fatalf("setup %q: %v", s, err)
		}
	}
}

func (l *liveDB) scalar(sql string) string {
	l.t.Helper()
	var out string
	if err := l.admin.QueryRow(context.Background(), sql).Scan(&out); err != nil {
		l.t.Fatalf("%s: %v", sql, err)
	}
	return out
}

func (l *liveDB) post(sub, body string) (int, http.Header, map[string]any) {
	l.t.Helper()
	token := signApp(l.t, appClaims(withClaim("sub", sub)))
	rec := l.rig.do(http.MethodPost, "/app-mcp/bulk/task", proven(token, testMCPKey, body))
	return rec.Code, rec.Header(), bodyOf(rec.Body.Bytes())
}

// The route answers {results:[{key, outcome, record}]} in request order, written as the caller.
func TestLiveBulkRouteCreatesAndUpdates(t *testing.T) {
	l := newLiveBulk(t)
	status, _, body := l.post(aliceUser, `{"records":[{"external_id":"a","title":"A"}]}`)
	if status != 200 {
		t.Fatalf("first call: %d %v", status, body)
	}
	status, _, body = l.post(aliceUser, `{"records":[{"external_id":"b","title":"B"},{"external_id":"a","title":"A2"}]}`)
	if status != 200 {
		t.Fatalf("second call: %d %v", status, body)
	}
	results, _ := body["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("results = %v", body["results"])
	}
	want := []struct{ key, outcome, title string }{{"b", "created", "B"}, {"a", "updated", "A2"}}
	for i, w := range want {
		r, _ := results[i].(map[string]any)
		rec, _ := r["record"].(map[string]any)
		if r["key"] != w.key || r["outcome"] != w.outcome || rec["title"] != w.title || rec["status"] != "open" || rec["id"] == nil {
			t.Errorf("result %d = %v, want key %s %s with title %s", i, r, w.key, w.outcome, w.title)
		}
		if _, leaked := rec["owner"]; leaked {
			t.Errorf("result %d carries a column that is not exposed: %v", i, rec)
		}
	}
	if got := l.scalar(fmt.Sprintf(`select owner::text from %s.task where external_id = 'b'`, l.schema)); got != aliceUser {
		t.Errorf("owner = %s, want the caller", got)
	}
}

// Row rules decide: an update of another user's row is refused (hidden, so a conflict, since the insert
// meets the unique key), and nothing in the call is written.
func TestLiveBulkRouteRowRulesRefuseAnotherUsersRow(t *testing.T) {
	l := newLiveBulk(t)
	l.post("00000000-0000-0000-0000-00000000000b", `{"records":[{"external_id":"bobs","title":"bob"}]}`)
	status, _, body := l.post(aliceUser, `{"records":[{"external_id":"mine"},{"external_id":"bobs","title":"x"}]}`)
	if status != http.StatusConflict || body["error"] != "conflict" || body["key"] != "bobs" {
		t.Fatalf("answer %d %v, want 409 conflict for bobs", status, body)
	}
	if got := l.scalar(fmt.Sprintf(`select count(*) from %s.task`, l.schema)); got != "1" {
		t.Errorf("rows = %s, want only bob's: the call rolled back", got)
	}
}

// A database error carries the record and a message, never SQL, a detail or a hint.
func TestLiveBulkRouteErrorsCarryNoDetail(t *testing.T) {
	l := newLiveBulk(t)
	status, _, body := l.post(aliceUser, `{"records":[{"external_id":"a","status":null}]}`)
	if status != http.StatusBadRequest || body["error"] != "invalid_record" || body["key"] != "a" {
		t.Fatalf("answer %d %v, want 400 invalid_record for a", status, body)
	}
	for _, v := range body {
		if s, ok := v.(string); ok && (strings.Contains(s, "Failing row") || strings.Contains(s, "INSERT")) {
			t.Errorf("the answer leaks detail: %v", body)
		}
	}
}

// T26: a cached GET of a cache-enabled table behaves after a bulk update exactly as it does after a REST
// PATCH. The response cache is time-to-live only on this server, so there is no REST-only invalidation a
// bulk write could skip: both leave the entry to expire, and a test that said otherwise would be
// describing a cache this server does not have.
func TestLiveT26BulkWritesLeaveTheCacheAsRESTWritesDo(t *testing.T) {
	l := newLiveBulk(t)
	cfg := apiconfig.DefaultApiConfig()
	cfg.Rest.CacheMaxTTL = 60
	cfg.Rest.CacheTables["task"] = apiconfig.RestTableCacheConfig{Enabled: true, AllowPublic: true}
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":1}]`))
	})
	cached := restcache.Middleware(restcache.Deps{
		Store: staticAPIConfig{cfg}, Cache: keyspacetest.New(), Config: &config.Config{Mode: "standalone", JWTSecret: "secret"},
		SchemaFor:      func(*http.Request) string { return l.schema },
		MaxRowsFor:     func(*http.Request) string { return "" },
		IdentityScoped: func(context.Context) (map[string]bool, bool) { return map[string]bool{"task": false}, true },
		Declared: func(*http.Request) map[string]proxy.TableCache {
			yes := true
			return map[string]proxy.TableCache{"task": {Enabled: &yes, Public: &yes}}
		},
		Invalidation: invalidationtest.Static{},
	}, upstream)
	get := func() string {
		req := httptest.NewRequest(http.MethodGet, "/task", nil)
		req.Header.Set("X-Supatype-Cache", "max-age=30")
		rec := httptest.NewRecorder()
		cached.ServeHTTP(rec, req)
		return rec.Header().Get("X-Supatype-Cache-Status")
	}
	patch := func() {
		rec := httptest.NewRecorder()
		cached.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/task?id=eq.1", strings.NewReader(`{"title":"x"}`)))
	}

	l.post(aliceUser, `{"records":[{"external_id":"a","title":"A"}]}`)
	if first := get(); first != "MISS" {
		t.Fatalf("first GET = %q, want MISS", first)
	}
	if second := get(); second != "HIT" {
		t.Fatalf("second GET = %q, want HIT", second)
	}
	patch()
	afterREST := get()
	if status, _, body := l.post(aliceUser, `{"records":[{"external_id":"a","title":"A2"}]}`); status != 200 {
		t.Fatalf("bulk update: %d %v", status, body)
	}
	afterBulk := get()
	if afterREST != afterBulk {
		t.Errorf("GET after a REST PATCH = %q but after a bulk update = %q: a write must treat the cache the same either way", afterREST, afterBulk)
	}
}

// staticAPIConfig serves one api config.
type staticAPIConfig struct{ cfg apiconfig.ApiConfig }

func (s staticAPIConfig) Get(context.Context) (apiconfig.ApiConfig, error) { return s.cfg, nil }
func (s staticAPIConfig) Set(context.Context, apiconfig.ApiConfig) error   { return nil }
