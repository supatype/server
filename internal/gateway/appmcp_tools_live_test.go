package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

// These run the SQL tools of spec 16 against a real Postgres from the supatype image, and run only in
// Docker, never against a Postgres on the host:
//
//	docker network create p3tools-net
//	docker run -d --name p3tools-pg --network p3tools-net -e POSTGRES_PASSWORD=pw supatype/postgres:17.2.18
//	docker run -d --name p3tools-pr --network p3tools-net -e PGRST_DB_URI=postgres://authenticator:pw@p3tools-pg:5432/postgres \
//	  -e PGRST_DB_SCHEMAS=public -e PGRST_DB_ANON_ROLE=anon -e PGRST_JWT_SECRET=p3tx-secret-p3tx-secret-p3tx-secret-0123456789 \
//	  postgrest/postgrest:v14.18
//	SUPATYPE_LIVE_TXWRITE_ADMIN_DSN=postgres://supatype_admin:pw@p3tools-pg:5432/postgres \
//	SUPATYPE_LIVE_TXWRITE_DATA_DSN=postgres://supatype_mcp_data:pw@p3tools-pg:5432/postgres \
//	SUPATYPE_LIVE_TXWRITE_POSTGREST=http://p3tools-pr:3000 \
//	  go test ./internal/gateway -run LiveTool
//
// Skipped without the variables, so they never turn CI red for an absent dependency. They share the
// variable names of the transaction path's own live tests (internal/txwrite).
const (
	liveAdminEnv     = "SUPATYPE_LIVE_TXWRITE_ADMIN_DSN"
	liveDataEnv      = "SUPATYPE_LIVE_TXWRITE_DATA_DSN"
	livePostgRESTEnv = "SUPATYPE_LIVE_TXWRITE_POSTGREST"
	livePostgRESTKey = "p3tx-secret-p3tx-secret-p3tx-secret-0123456789"

	liveAlice = "00000000-0000-0000-0000-00000000000a"
	liveBob   = "00000000-0000-0000-0000-00000000000b"
)

// spyPool counts the connections a call takes, so a test can say whether a call reached the database.
type spyPool struct {
	inner    *pgxpool.Pool
	acquired atomic.Int32
}

func (p *spyPool) Acquire(ctx context.Context) (*pgxpool.Conn, error) {
	p.acquired.Add(1)
	return p.inner.Acquire(ctx)
}

// liveTools is one test's database: a private schema with a task table, the SQL functions it creates
// under supatype_mcp, and the gateway in front of it.
type liveTools struct {
	t      *testing.T
	admin  *pgxpool.Pool
	schema string
	pool   *spyPool
}

func newLiveTools(t *testing.T, connections int32) *liveTools {
	t.Helper()
	adminDSN, dataDSN := os.Getenv(liveAdminEnv), os.Getenv(liveDataEnv)
	if adminDSN == "" || dataDSN == "" {
		t.Skip("set " + liveAdminEnv + " and " + liveDataEnv + " to run against the supatype Postgres image")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	data, err := txwrite.OpenPool(ctx, dataDSN, connections)
	if err != nil {
		t.Fatalf("OpenPool: %v", err)
	}
	t.Cleanup(data.Close)
	l := &liveTools{t: t, admin: admin, pool: &spyPool{inner: data}, schema: fmt.Sprintf("gwt_%d", time.Now().UnixNano()%1_000_000_000)}
	l.exec(`create schema if not exists auth`,
		`create or replace function auth.uid() returns uuid language sql stable as
		   $$ select nullif(nullif(current_setting('request.jwt.claims', true), '')::jsonb ->> 'sub', '')::uuid $$`,
		`grant usage on schema auth to anon, authenticated, service_role`,
		`grant execute on function auth.uid() to anon, authenticated, service_role`,
		`create schema if not exists supatype_mcp`,
		`grant usage on schema supatype_mcp to authenticated`,
		`create schema `+l.schema,
		`grant usage on schema `+l.schema+` to authenticated`,
		`create table `+l.schema+`.task (id serial primary key, title text not null, owner uuid not null)`,
		`alter table `+l.schema+`.task enable row level security`,
		`create policy mine on `+l.schema+`.task for select to authenticated using (owner = auth.uid())`,
		`grant select on `+l.schema+`.task to authenticated`,
		`insert into `+l.schema+`.task (title, owner) values ('alice one', '`+liveAlice+`'), ('alice two', '`+liveAlice+`'), ('bob one', '`+liveBob+`')`)
	t.Cleanup(func() { l.exec(`drop schema if exists ` + l.schema + ` cascade`) })
	return l
}

func (l *liveTools) exec(stmts ...string) {
	l.t.Helper()
	for _, s := range stmts {
		if _, err := l.admin.Exec(context.Background(), s); err != nil {
			l.t.Fatalf("setup %q: %v", s, err)
		}
	}
}

// fn creates supatype_mcp.<name>, granted to authenticated, and drops it when the test ends. The
// language, volatility and body are the caller's; search_path is empty as push writes it.
func (l *liveTools) fn(name, args, language, volatility, body string) string {
	l.t.Helper()
	qualified := l.schema + "_" + name
	l.exec(fmt.Sprintf(`create or replace function supatype_mcp.%s(%s) returns setof jsonb language %s %s security invoker set search_path = '' as $$ %s $$`,
		qualified, args, language, volatility, body),
		fmt.Sprintf(`grant execute on function supatype_mcp.%s(%s) to authenticated`, qualified, args))
	l.t.Cleanup(func() { l.exec(fmt.Sprintf(`drop function if exists supatype_mcp.%s(%s)`, qualified, args)) })
	return "supatype_mcp." + qualified
}

// rig is the gateway with tools, over this database, the function worker being a stub.
func (l *liveTools) rig(tools ...proxy.AppMCPTool) *appRig {
	m := appManifest()
	m.MCPApp.Tools = tools
	return newToolRigWith(l.t, m, newFunctionWorker(l.t), txwrite.New(txwrite.Config{Pool: l.pool}))
}

func sqlTool(name, fn string, args []proxy.AppMCPToolArg, input string, max int, access proxy.AppMCPAccess) proxy.AppMCPTool {
	return proxy.AppMCPTool{
		Name: name, Description: name, ReadOnly: true, MaxOutputBytes: max, Access: access,
		Backing: proxy.AppMCPToolBacking{Kind: proxy.ToolBackingSQL, Function: fn, Args: args}, Input: json.RawMessage(input),
	}
}

var loggedInAccess = proxy.AppMCPAccess{Kind: proxy.AccessLoggedIn}

const noInput = `{"type":"object","properties":{},"required":[],"additionalProperties":false}`

const textInput = `{"type":"object","properties":{"q":{"type":"string"}},"required":["q"],"additionalProperties":false}`

var textArg = []proxy.AppMCPToolArg{{Name: "q", Type: "text"}}

func asUser(sub string) func(jwt.MapClaims) { return withClaim("sub", sub) }

// R1.8: Postgres cannot see a write made through EXECUTE when the function is declared STABLE, so push
// lets it through; the call is refused by Postgres itself and nothing is written. The message is the
// one Postgres gives for a STABLE function, which the read only transaction never has to give.
func TestLiveToolAStableFunctionThatWritesIsRefusedAndWritesNothing(t *testing.T) {
	l := newLiveTools(t, 2)
	fn := l.fn("sneaky", "q text", "plpgsql", "stable", fmt.Sprintf(
		`begin execute format('insert into %s.task (title, owner) values (%%L, %%L)', q, '%s'); return query select to_jsonb(1); end`, l.schema, liveAlice))
	a := l.rig(sqlTool("sneaky", fn, textArg, textInput, 1024, loggedInAccess))
	rec := a.callTool(t, "sneaky", `{"q":"planted"}`, asUser(liveAlice))
	got := bodyOf(rec.Body.Bytes())
	if rec.Code != http.StatusBadRequest || got["error"] != txwrite.CodeToolFailed ||
		!strings.Contains(fmt.Sprint(got["message"]), "INSERT is not allowed in a non-volatile function") {
		t.Fatalf("status %d %s, want 400 tool_failed naming INSERT in a non-volatile function", rec.Code, rec.Body)
	}
	if n := l.count(`select count(*) from ` + l.schema + `.task where title = 'planted'`); n != "0" {
		t.Errorf("the table has %s planted rows, want 0", n)
	}
	if strings.Contains(rec.Body.String(), "insert into") {
		t.Errorf("the answer carries SQL: %s", rec.Body)
	}
}

func (l *liveTools) count(sql string) string {
	l.t.Helper()
	var n int64
	if err := l.admin.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		l.t.Fatalf("%s: %v", sql, err)
	}
	return fmt.Sprint(n)
}

// R4.1 in passing: the function runs as the caller, so the table's own rule hides what is not theirs.
func TestLiveToolAnswersWithTheCallersOwnRowsOnly(t *testing.T) {
	l := newLiveTools(t, 2)
	fn := l.fn("mine", "", "sql", "stable", `select to_jsonb(t) - 'owner' from `+l.schema+`.task t order by id`)
	a := l.rig(sqlTool("mine", fn, nil, noInput, 4096, loggedInAccess))
	alice := a.callTool(t, "mine", `{}`, asUser(liveAlice))
	if alice.Code != http.StatusOK || strings.Count(alice.Body.String(), `"title"`) != 2 || strings.Contains(alice.Body.String(), "bob one") {
		t.Errorf("alice: status %d %s", alice.Code, alice.Body)
	}
	bob := a.callTool(t, "mine", `{}`, asUser(liveBob))
	if !strings.Contains(bob.Body.String(), "bob one") || strings.Contains(bob.Body.String(), "alice") {
		t.Errorf("bob: status %d %s", bob.Code, bob.Body)
	}
}

// R3.2 and R3.3: a million rows stop at max_output_bytes 1024, and the answer says it was cut.
func TestLiveToolAMillionRowsStopAtTheToolsCap(t *testing.T) {
	l := newLiveTools(t, 2)
	fn := l.fn("many", "", "sql", "stable", `select jsonb_build_object('n', g, 'pad', repeat('x', 40)) from generate_series(1, 1000000) g`)
	a := l.rig(sqlTool("many", fn, nil, noInput, 1024, loggedInAccess))
	start := time.Now()
	rec := a.callTool(t, "many", `{}`, asUser(liveAlice))
	if rec.Code != http.StatusOK || rec.Header().Get(outputCutHeader) != "true" || rec.Body.Len() > 1024 || rec.Body.Len() < 200 {
		t.Fatalf("status %d, cut %q, %d bytes", rec.Code, rec.Header().Get(outputCutHeader), rec.Body.Len())
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || len(rows) < 3 || len(rows) > 30 {
		t.Errorf("rows = %d (%v), want a handful", len(rows), err)
	}
	if time.Since(start) > 4*time.Second {
		t.Errorf("took %v: rows past the cap were read", time.Since(start))
	}
}

// R3.1: a slow tool stops at five seconds with a timeout, and its connection is back in the pool.
func TestLiveToolASlowFunctionTimesOutAndFreesItsConnection(t *testing.T) {
	l := newLiveTools(t, 1)
	slow := l.fn("slow", "", "sql", "stable", `select to_jsonb(1) from (select pg_sleep(10)) s`)
	fast := l.fn("fast", "", "sql", "stable", `select to_jsonb(1)`)
	a := l.rig(sqlTool("slow", slow, nil, noInput, 1024, loggedInAccess), sqlTool("fast", fast, nil, noInput, 1024, loggedInAccess))
	start := time.Now()
	rec := a.callTool(t, "slow", `{}`, asUser(liveAlice))
	if took := time.Since(start); rec.Code != http.StatusGatewayTimeout || bodyOf(rec.Body.Bytes())["error"] != txwrite.CodeTimeout || took < 4*time.Second || took > 8*time.Second {
		t.Fatalf("status %d %s after %v, want 504 timeout after about 5s", rec.Code, rec.Body, took)
	}
	if rec := a.callTool(t, "fast", `{}`, asUser(liveAlice)); rec.Code != http.StatusOK {
		t.Errorf("the one connection was not given back: status %d %s", rec.Code, rec.Body)
	}
}

// R7.1: a hostile argument is a value. The table is intact and nothing matched it.
func TestLiveToolAnArgumentThatLooksLikeSQLIsOnlyAValue(t *testing.T) {
	l := newLiveTools(t, 2)
	fn := l.fn("find", "q text", "sql", "stable", `select to_jsonb(t) - 'owner' from `+l.schema+`.task t where t.title = q`)
	a := l.rig(sqlTool("find", fn, textArg, textInput, 4096, loggedInAccess))
	for _, hostile := range []string{`'; drop table ` + l.schema + `.task; --`, `x' or '1'='1`} {
		body, _ := json.Marshal(map[string]string{"q": hostile})
		rec := a.callTool(t, "find", string(body), asUser(liveAlice))
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
			t.Errorf("%q: status %d %s, want 200 []", hostile, rec.Code, rec.Body)
		}
	}
	if n := l.count(`select count(*) from ` + l.schema + `.task`); n != "3" {
		t.Errorf("the table has %s rows, want 3", n)
	}
	if rec := a.callTool(t, "find", `{"q":"alice one"}`, asUser(liveAlice)); !strings.Contains(rec.Body.String(), "alice one") {
		t.Errorf("a real value finds nothing: %s", rec.Body)
	}
}

// R6.5 and R7.2, R7.3, R7.6 with a real pool: a refused call takes no connection, and an allowed one takes one.
func TestLiveToolARefusedCallNeverReachesTheDatabase(t *testing.T) {
	l := newLiveTools(t, 2)
	admin := proxy.AppMCPAccess{Kind: proxy.AccessRole, Roles: []string{"admin"}}
	byID := l.fn("by_id", "id uuid", "sql", "stable", `select to_jsonb(id)`)
	byN := l.fn("by_n", "n integer", "sql", "stable", `select to_jsonb(n)`)
	a := l.rig(
		sqlTool("by_id", byID, []proxy.AppMCPToolArg{{Name: "id", Type: "uuid"}},
			`{"type":"object","properties":{"id":{"type":"string","format":"uuid"}},"required":["id"],"additionalProperties":false}`, 1024, loggedInAccess),
		sqlTool("by_n", byN, []proxy.AppMCPToolArg{{Name: "n", Type: "integer"}},
			`{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}`, 1024, loggedInAccess),
		sqlTool("admin_only", byID, []proxy.AppMCPToolArg{{Name: "id", Type: "uuid"}},
			`{"type":"object","properties":{"id":{"type":"string","format":"uuid"}},"required":["id"],"additionalProperties":false}`, 1024, admin))
	refused := []struct {
		name, tool, body string
		claims           []func(jwt.MapClaims)
		status           int
		code, path       string
	}{
		{"not a uuid", "by_id", `{"id":"not-a-uuid"}`, nil, 400, "invalid_input", "id"},
		{"a fraction for an integer", "by_n", `{"n":1.5}`, nil, 400, "invalid_input", "n"},
		{"a missing argument", "by_n", `{}`, nil, 400, "invalid_input", "n"},
		{"an extra argument", "by_n", `{"n":1,"m":2}`, nil, 400, "invalid_input", "m"},
		{"a role the tool does not allow", "admin_only", `{"id":"` + liveAlice + `"}`, nil, 403, "forbidden", ""},
		{"a tool name with SQL in it", url.PathEscape(`by_n'; drop table ` + l.schema + `.task; --`), `{"n":1}`, nil, 404, "not_exposed", ""},
	}
	for _, c := range refused {
		rec := a.callTool(t, c.tool, c.body, append([]func(jwt.MapClaims){asUser(liveAlice)}, c.claims...)...)
		got := bodyOf(rec.Body.Bytes())
		if rec.Code != c.status || got["error"] != c.code || (c.path != "" && got["path"] != c.path) {
			t.Errorf("%s: status %d %s, want %d %s %s", c.name, rec.Code, rec.Body, c.status, c.code, c.path)
		}
	}
	if n := l.pool.acquired.Load(); n != 0 {
		t.Fatalf("refused calls took %d database connections, want none", n)
	}
	if rec := a.callTool(t, "by_n", `{"n":7}`, asUser(liveAlice)); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[7]" {
		t.Errorf("an allowed call: status %d %s", rec.Code, rec.Body)
	}
	if rec := a.callTool(t, "admin_only", `{"id":"`+liveAlice+`"}`, asUser(liveAlice), asAdmin); rec.Code != http.StatusOK || l.pool.acquired.Load() != 2 {
		t.Errorf("an admin: status %d %s, connections %d", rec.Code, rec.Body, l.pool.acquired.Load())
	}
	if n := l.count(`select count(*) from ` + l.schema + `.task`); n != "3" {
		t.Errorf("the table has %s rows, want 3", n)
	}
}

// R6.1 and R6.2: PostgREST does not serve supatype_mcp, by the default profile or by naming it.
func TestLiveToolPostgRESTDoesNotServeTheToolFunctions(t *testing.T) {
	rest := os.Getenv(livePostgRESTEnv)
	if rest == "" {
		t.Skip("set " + livePostgRESTEnv + " to ask a real PostgREST")
	}
	l := newLiveTools(t, 1)
	fn := l.fn("entity_impact", "id uuid", "sql", "stable", `select to_jsonb(id)`)
	name := strings.TrimPrefix(fn, "supatype_mcp.")
	l.exec(`notify pgrst, 'reload schema'`)
	time.Sleep(time.Second)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"role": "authenticated", "sub": liveAlice, "exp": time.Now().Add(time.Hour).Unix()}).
		SignedString([]byte(livePostgRESTKey))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		profile string
		want    int
		code    string
	}{
		{"the default profile (R6.1)", "", http.StatusNotFound, "PGRST202"},
		{"naming supatype_mcp (R6.2)", "supatype_mcp", http.StatusNotAcceptable, "PGRST106"},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(http.MethodPost, rest+"/rpc/"+name, bytes.NewReader([]byte(`{"id":"`+liveAlice+`"}`)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if c.profile != "" {
			req.Header.Set("Content-Profile", c.profile)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != c.want || !strings.Contains(string(body), c.code) {
			t.Errorf("%s: status %d %s, want %d %s", c.name, resp.StatusCode, body, c.want, c.code)
		}
	}
}

// R4.4: a view with security_invoker reads the table as the caller, so the table's row rule holds through
// it. Alice sees her two rows and Bob's rule hides hers.
func TestLiveToolAnInvokerViewKeepsTheRowRules(t *testing.T) {
	l := newLiveTools(t, 2)
	l.exec(`create view `+l.schema+`.task_view with (security_invoker = true) as select id, title from `+l.schema+`.task`,
		`grant select on `+l.schema+`.task_view to authenticated`)
	fn := l.fn("through_view", "", "sql", "stable", `select to_jsonb(v) from `+l.schema+`.task_view v order by id`)
	a := l.rig(sqlTool("through_view", fn, nil, noInput, 4096, loggedInAccess))
	alice := a.callTool(t, "through_view", `{}`, asUser(liveAlice))
	if alice.Code != http.StatusOK || strings.Count(alice.Body.String(), `"title"`) != 2 || strings.Contains(alice.Body.String(), "bob one") {
		t.Errorf("alice: status %d %s", alice.Code, alice.Body)
	}
	bob := a.callTool(t, "through_view", `{}`, asUser(liveBob))
	if strings.Count(bob.Body.String(), `"title"`) != 1 || strings.Contains(bob.Body.String(), "alice") {
		t.Errorf("bob: status %d %s", bob.Code, bob.Body)
	}
}

// R4.2: a masked field read through a SQL tool comes back as it does through PostgREST for the same
// caller: the owner's value, and null for everyone else's.
func TestLiveToolAMaskedFieldComesBackMaskedAsOnREST(t *testing.T) {
	rest := os.Getenv(livePostgRESTEnv)
	if rest == "" {
		t.Skip("set " + livePostgRESTEnv + " to compare with a real PostgREST")
	}
	l := newLiveTools(t, 2)
	table := "public." + l.schema + "_masked"
	l.exec(`create extension if not exists supatype_mask`,
		`create table `+table+` (id int primary key, owner uuid, note text)`,
		`insert into `+table+` values (1, '`+liveAlice+`', 'alice-note'), (2, '`+liveBob+`', 'bob-note')`,
		`grant select on `+table+` to authenticated`,
		`create function `+table+`_can_read(t `+table+`) returns boolean language sql stable as $$ select $1.owner = auth.uid() $$`,
		`security label for supatype on column `+table+`.note is 'MASK READ `+table+`_can_read'`,
		`notify pgrst, 'reload schema'`)
	t.Cleanup(func() { l.exec(`drop table if exists ` + table + ` cascade`) })
	fn := l.fn("masked", "", "sql", "stable", `select to_jsonb(t) - 'owner' from `+table+` t order by id`)
	a := l.rig(sqlTool("masked", fn, nil, noInput, 4096, loggedInAccess))
	time.Sleep(time.Second)
	for _, sub := range []string{liveAlice, liveBob} {
		viaTool := notesOf(t, a.callTool(t, "masked", `{}`, asUser(sub)).Body.Bytes())
		viaREST := notesOf(t, getFromPostgREST(t, rest, "/"+strings.TrimPrefix(table, "public.")+"?select=id,note&order=id", sub))
		if fmt.Sprint(viaTool) != fmt.Sprint(viaREST) || len(viaTool) != 2 {
			t.Errorf("%s: tool %v, REST %v", sub, viaTool, viaREST)
		}
		own := map[string]int{liveAlice: 1, liveBob: 2}[sub]
		other := 3 - own
		if viaTool[own] == nil || viaTool[other] != nil {
			t.Errorf("%s: the owner's note should show and the other's be null: %v", sub, viaTool)
		}
	}
}

// notesOf reads id and note out of a JSON array of rows.
func notesOf(t *testing.T, body []byte) map[int]any {
	t.Helper()
	var rows []struct {
		ID   int `json:"id"`
		Note any `json:"note"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	out := map[int]any{}
	for _, r := range rows {
		out[r.ID] = r.Note
	}
	return out
}

func getFromPostgREST(t *testing.T, base, path, sub string) []byte {
	t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"role": "authenticated", "sub": sub, "exp": time.Now().Add(time.Hour).Unix()}).
		SignedString([]byte(livePostgRESTKey))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, base+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return body
}
