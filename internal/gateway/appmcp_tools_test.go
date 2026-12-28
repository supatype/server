package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

// These are the custom tool route's tests (Phase-15.6 phase 3, spec 7.2 and the gateway cases of spec 16).
// The SQL cases that need a database are in appmcp_tools_live_test.go.

const toolAnonKey = "anon-key-for-tools"

// funcCall is one request the project's function worker received.
type funcCall struct {
	method, path, body string
	header             http.Header
}

// functionWorker stands in for the functions worker, answering every call with status and body.
type functionWorker struct {
	srv    *httptest.Server
	mu     sync.Mutex
	calls  []funcCall
	status int
	body   string
}

func newFunctionWorker(t *testing.T) *functionWorker {
	t.Helper()
	w := &functionWorker{status: http.StatusOK, body: `{"ok":true}`}
	w.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.mu.Lock()
		w.calls = append(w.calls, funcCall{method: r.Method, path: r.URL.Path, body: string(raw), header: r.Header.Clone()})
		status, body := w.status, w.body
		w.mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(status)
		_, _ = rw.Write([]byte(body))
	}))
	t.Cleanup(w.srv.Close)
	return w
}

func (w *functionWorker) seen() []funcCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]funcCall(nil), w.calls...)
}

// countingPool is a data pool that has no database: every Acquire is counted and refused, so a test can
// say whether a call got as far as the database.
type countingPool struct{ acquired atomic.Int32 }

func (p *countingPool) Acquire(context.Context) (*pgxpool.Conn, error) {
	p.acquired.Add(1)
	return nil, errors.New("no database in this test")
}

// toolManifest is Acme Tasks with custom tools: a function tool, one that writes and asks first, one only
// an admin may call, and two SQL tools.
func toolManifest() *proxy.RouteManifest {
	m := appManifest()
	loggedIn := proxy.AppMCPAccess{Kind: proxy.AccessLoggedIn}
	fn := func(name string) proxy.AppMCPToolBacking {
		return proxy.AppMCPToolBacking{Kind: proxy.ToolBackingFunction, Function: name}
	}
	m.MCPApp.Tools = []proxy.AppMCPTool{
		{Name: "summarise_week", Description: "Summarise the week", Backing: fn("summarise-week"), Access: loggedIn, ReadOnly: true, MaxOutputBytes: 1024,
			Input: json.RawMessage(`{"type":"object","properties":{"since":{"type":"string","format":"date"},"limit":{"type":"integer"},"tags":{"type":"array","items":{"type":"string"}},"mode":{"type":"string","enum":["a","b"]},"free":{},"nested":{"type":"object","properties":{"x":{"type":"object","properties":{"y":{"type":"string"}}}}}},"required":[],"additionalProperties":false}`)},
		{Name: "archive_done", Description: "Archive done tasks", Backing: fn("archive-done"), Access: loggedIn, Destructive: true, Confirm: true, MaxOutputBytes: 4096,
			Input: json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`)},
		{Name: "admin_report", Description: "Admin report", Backing: fn("admin-report"), ReadOnly: true, MaxOutputBytes: 4096,
			Access: proxy.AppMCPAccess{Kind: proxy.AccessRole, Roles: []string{"admin"}},
			Input:  json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`)},
		{Name: "entity_impact", Description: "Impact of an entity", ReadOnly: true, MaxOutputBytes: 1024, Access: loggedIn,
			Backing: proxy.AppMCPToolBacking{Kind: proxy.ToolBackingSQL, Function: "supatype_mcp.entity_impact", Args: []proxy.AppMCPToolArg{{Name: "entity_id", Type: "uuid"}}},
			Input:   json.RawMessage(`{"type":"object","properties":{"entity_id":{"type":"string","format":"uuid"}},"required":["entity_id"],"additionalProperties":false}`)},
		{Name: "top_tasks", Description: "Top tasks", ReadOnly: true, MaxOutputBytes: 1024, Access: loggedIn,
			Backing: proxy.AppMCPToolBacking{Kind: proxy.ToolBackingSQL, Function: "supatype_mcp.top_tasks", Args: []proxy.AppMCPToolArg{{Name: "n", Type: "integer"}}},
			Input:   json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}`)},
	}
	return m
}

// toolRig is the gateway in front of a function worker, with an executor whose pool counts.
type toolRig struct {
	*appRig
	worker *functionWorker
	pool   *countingPool
}

func newToolRig(t *testing.T, mutate func(*proxy.RouteManifest)) *toolRig {
	t.Helper()
	m := toolManifest()
	if mutate != nil {
		mutate(m)
	}
	worker, pool := newFunctionWorker(t), &countingPool{}
	return &toolRig{appRig: newToolRigWith(t, m, worker, txwrite.New(txwrite.Config{Pool: pool})), worker: worker, pool: pool}
}

// newToolRigWith is the app rig pointed at worker as its functions worker, with exec as its transaction path.
func newToolRigWith(t *testing.T, m *proxy.RouteManifest, worker *functionWorker, exec *txwrite.Executor, extra ...DepsOption) *appRig {
	t.Helper()
	a := &appRig{sessions: &fakeSessions{}, keys: &fakeKeys{}}
	a.rig = newRigWith(t, "dev", m,
		append([]DepsOption{WithAppMCP(a.keys, appIssuer), WithSessionCheck(a.sessions.check), WithTxWrite(exec)}, extra...),
		withMCPKey, func(c *config.Config) { c.FunctionsWorkerURL, c.AnonKey = worker.srv.URL, toolAnonKey })
	return a
}

// callTool posts body to the tool route as the caller the claims describe.
func (a *appRig) callTool(t *testing.T, name, body string, claims ...func(jwt.MapClaims)) *httptest.ResponseRecorder {
	t.Helper()
	return a.callToolAs(t, name, body, signApp(t, appClaims(claims...)))
}

func (a *appRig) callToolAs(t *testing.T, name, body, token string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	return a.do(http.MethodPost, "/app-mcp/tools/"+name, func(req *http.Request) {
		proven(token, testMCPKey, body)(req)
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
	})
}

func asAdmin(c jwt.MapClaims) { c["app_metadata"] = map[string]any{"role": "admin"} }

// Every refusal of spec 7.1 answers with its status and code, and none of them gets as far as the
// function or the database (R6.5, R6.6, R7.2, R7.3, R7.6, and the refusals of 7.2).
func TestACustomToolCallIsRefusedBeforeItRuns(t *testing.T) {
	cases := []struct {
		name     string
		tool     string
		body     string
		claims   []func(jwt.MapClaims)
		status   int
		code     string
		path     string
		switched bool
	}{
		{name: "a tool the schema does not declare", tool: "no_such_tool", body: `{}`, status: 404, code: "not_exposed"},
		{name: "a tool switched off", tool: "summarise_week", body: `{}`, status: 404, code: "not_exposed", switched: true},
		{name: "a writing tool for a token that only reads", tool: "archive_done", body: `{}`, status: 403, code: "insufficient_scope", claims: []func(jwt.MapClaims){withScope("mcp:read")}},
		{name: "a role the tool does not allow", tool: "admin_report", body: `{}`, status: 403, code: "forbidden"},
		{name: "a required argument missing", tool: "entity_impact", body: `{}`, status: 400, code: "invalid_input", path: "entity_id"},
		{name: "an argument the tool does not take", tool: "summarise_week", body: `{"since":"2026-11-01","extra":1}`, status: 400, code: "invalid_input", path: "extra"},
		{name: "a string given a number", tool: "summarise_week", body: `{"since":5}`, status: 400, code: "invalid_input", path: "since"},
		{name: "a date that is not one", tool: "summarise_week", body: `{"since":"yesterday"}`, status: 400, code: "invalid_input", path: "since"},
		{name: "a whole number given a fraction", tool: "summarise_week", body: `{"limit":1.5}`, status: 400, code: "invalid_input", path: "limit"},
		{name: "a value outside the enum", tool: "summarise_week", body: `{"mode":"c"}`, status: 400, code: "invalid_input", path: "mode"},
		{name: "a wrong item in a list", tool: "summarise_week", body: `{"tags":["a",2]}`, status: 400, code: "invalid_input", path: "tags[1]"},
		{name: "a uuid that is not one", tool: "entity_impact", body: `{"entity_id":"not-a-uuid"}`, status: 400, code: "invalid_input", path: "entity_id"},
		{name: "an integer given 1.5", tool: "top_tasks", body: `{"n":1.5}`, status: 400, code: "invalid_input", path: "n"},
		{name: "a body that is not JSON", tool: "summarise_week", body: `{"since":`, status: 400, code: "invalid_input"},
		{name: "a body that is not an object", tool: "summarise_week", body: `[1]`, status: 400, code: "invalid_input"},
		{name: "arguments nested too deep", tool: "summarise_week", body: `{"free":[[[[[[[[1]]]]]]]]}`, status: 400, code: "invalid_input"},
		{name: "a body that is too large", tool: "summarise_week", body: `{"free":"` + strings.Repeat("a", maxToolBody) + `"}`, status: 400, code: "invalid_input"},
		{name: "a body padded with blanks past the limit", tool: "summarise_week", body: `{}` + strings.Repeat(" ", maxToolBody), status: 400, code: "invalid_input"},
		{name: "the name of SQL, not of a tool", tool: url.PathEscape(`x'; drop table task; --`), body: `{}`, status: 404, code: "not_exposed"},
		{name: "a name that tries to be another tool", tool: url.PathEscape(`entity_impact' or '1'='1`), body: `{}`, status: 404, code: "not_exposed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newToolRig(t, func(m *proxy.RouteManifest) {
				if c.switched {
					m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{c.tool: {All: true}}
				}
			})
			rec := r.callTool(t, c.tool, c.body, c.claims...)
			got := bodyOf(rec.Body.Bytes())
			if rec.Code != c.status || got["error"] != c.code {
				t.Fatalf("status %d %s, want %d %s", rec.Code, rec.Body, c.status, c.code)
			}
			if c.path != "" && got["path"] != c.path {
				t.Errorf("path = %v, want %q", got["path"], c.path)
			}
			if c.code == "insufficient_scope" && !strings.Contains(rec.Header().Get("WWW-Authenticate"), `insufficient_scope`) {
				t.Errorf("no step-up challenge: %q", rec.Header().Get("WWW-Authenticate"))
			}
			if n := len(r.worker.seen()); n != 0 || r.pool.acquired.Load() != 0 {
				t.Errorf("a refused call ran: %d function calls, %d database connections", n, r.pool.acquired.Load())
			}
		})
	}
}

// The role comes from app_metadata the way auth.role() reads it, so an admin passes the rule that a
// plain user does not.
func TestAnAdminMayCallAnAdminTool(t *testing.T) {
	r := newToolRig(t, nil)
	rec := r.callTool(t, "admin_report", `{}`, asAdmin)
	if rec.Code != http.StatusOK || len(r.worker.seen()) != 1 {
		t.Fatalf("status %d %s, function calls %d", rec.Code, rec.Body, len(r.worker.seen()))
	}
}

func TestAccessRulesJudgeTheCaller(t *testing.T) {
	user := appCaller{sub: "u1", claims: jwt.MapClaims{"role": "authenticated"}}
	admin := appCaller{sub: "u2", claims: jwt.MapClaims{"role": "authenticated", "app_metadata": map[string]any{"role": "admin"}}}
	role := func(r ...string) proxy.AppMCPAccess { return proxy.AppMCPAccess{Kind: proxy.AccessRole, Roles: r} }
	not := func(r proxy.AppMCPAccess) proxy.AppMCPAccess {
		return proxy.AppMCPAccess{Kind: proxy.AccessNot, Rule: &r}
	}
	cases := []struct {
		name   string
		rule   proxy.AppMCPAccess
		caller appCaller
		want   bool
	}{
		{"public", proxy.AppMCPAccess{Kind: proxy.AccessPublic}, user, true},
		{"logged in", proxy.AppMCPAccess{Kind: proxy.AccessLoggedIn}, user, true},
		{"logged in without a subject", proxy.AppMCPAccess{Kind: proxy.AccessLoggedIn}, appCaller{}, false},
		{"the token's own role", role("authenticated"), user, true},
		{"app_metadata role wins", role("authenticated"), admin, false},
		{"admin", role("editor", "admin"), admin, true},
		{"a role nobody has", role("root"), admin, false},
		{"a role rule naming no role", role(), admin, false},
		{"any of", proxy.AppMCPAccess{Kind: proxy.AccessAny, Rules: []proxy.AppMCPAccess{role("admin"), role("authenticated")}}, user, true},
		{"all of, one failing", proxy.AppMCPAccess{Kind: proxy.AccessAll, Rules: []proxy.AppMCPAccess{role("admin"), {Kind: proxy.AccessLoggedIn}}}, user, false},
		{"all of, all passing", proxy.AppMCPAccess{Kind: proxy.AccessAll, Rules: []proxy.AppMCPAccess{role("admin"), {Kind: proxy.AccessLoggedIn}}}, admin, true},
		{"not a role", not(role("admin")), user, true},
		{"not a role, held", not(role("admin")), admin, false},
		{"an empty any", proxy.AppMCPAccess{Kind: proxy.AccessAny}, user, false},
		{"an empty all", proxy.AppMCPAccess{Kind: proxy.AccessAll}, user, false},
		{"a rule nobody wrote", proxy.AppMCPAccess{}, user, false},
		{"a kind this server does not know", proxy.AppMCPAccess{Kind: "owner"}, user, false},
		{"not of a kind it does not know", not(proxy.AppMCPAccess{Kind: "owner"}), user, false},
		{"not with no rule", proxy.AppMCPAccess{Kind: proxy.AccessNot}, user, false},
		{"any holding one it cannot read", proxy.AppMCPAccess{Kind: proxy.AccessAny, Rules: []proxy.AppMCPAccess{role("authenticated"), {Kind: "owner"}}}, user, false},
	}
	for _, c := range cases {
		if got := toolAllowed(c.rule, c.caller); got != c.want {
			t.Errorf("%s: allowed = %v, want %v", c.name, got, c.want)
		}
	}
}

// The function gets the minted token, the markers and the arguments, and the caller's own headers go no
// further. There is no caller header: the function asks the auth server who the bearer is.
func TestAFunctionToolReachesTheFunctionsUpstreamAsTheUser(t *testing.T) {
	r := newToolRig(t, nil)
	r.worker.body = `{"summary":"ok"}`
	before := time.Now()
	rec := r.callToolAs(t, "summarise_week", `{"since":"2026-11-24","limit":3}`, signApp(t, appClaims()),
		"X-Supatype-Mcp-Caller", "forged", "X-Supatype-Mcp-Tool", "forged", "X-Supatype-Mcp-Client", "forged",
		"X-Supatype-Via", "forged", "X-Supatype-Acting-Mode", "elevated", "Cookie", "session=1")
	if rec.Code != http.StatusOK || rec.Body.String() != `{"summary":"ok"}` {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	seen := r.worker.seen()
	if len(seen) != 1 {
		t.Fatalf("function calls = %d, want 1", len(seen))
	}
	got := seen[0]
	if got.method != http.MethodPost || got.path != "/functions/v1/summarise-week" || got.body != `{"since":"2026-11-24","limit":3}` {
		t.Errorf("function saw %s %s %s", got.method, got.path, got.body)
	}
	for header, want := range map[string]string{
		"Apikey": toolAnonKey, "X-Supatype-Via": "mcp", "X-Supatype-Mcp-Client": "client-1", "X-Supatype-Mcp-Tool": "summarise_week",
	} {
		if got.header.Get(header) != want {
			t.Errorf("%s = %q, want %q", header, got.header.Get(header), want)
		}
	}
	for _, leaked := range []string{"X-Supatype-Mcp-Caller", "X-Supatype-Acting-Mode", "Cookie", "X-Supatype-Mcp-Proof"} {
		if got.header.Get(leaked) != "" {
			t.Errorf("the function was sent %s: %q", leaked, got.header.Get(leaked))
		}
	}
	assertMintedToken(t, strings.TrimPrefix(got.header.Get("Authorization"), "Bearer "), before)
}

// assertMintedToken checks the token a function or the database is given: signed with the project secret,
// for the user audience, the user's own claims, no scope, and valid for at most a minute.
func assertMintedToken(t *testing.T, token string, issuedAfter time.Time) {
	t.Helper()
	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) { return []byte(testJWTSecret), nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired()); err != nil {
		t.Fatalf("the minted token does not verify with the project secret: %v", err)
	}
	if _, err := jwt.ParseWithClaims(token, jwt.MapClaims{}, func(*jwt.Token) (any, error) { return []byte("another-secret-another-secret-12"), nil }); err == nil {
		t.Error("the minted token verifies with another secret")
	}
	aud, _ := claims.GetAudience()
	if len(aud) != 1 || aud[0] != "authenticated" || claims["sub"] != "user-1" || claims["role"] != "authenticated" {
		t.Errorf("claims = %v", claims)
	}
	if _, has := claims["scope"]; has {
		t.Errorf("the MCP grant leaked into the user token: %v", claims["scope"])
	}
	exp, _ := claims.GetExpirationTime()
	if life := exp.Sub(issuedAfter); life > 61*time.Second || life <= 0 {
		t.Errorf("lifetime = %v, want at most 60s", life)
	}
}

// R6: nothing a client sends can name itself the MCP, a tool or a caller to a function.
func TestAClientCannotSetTheMCPMarkersOnAFunctionCall(t *testing.T) {
	r := newRig(t, "dev")
	rec := r.do(http.MethodPost, "/functions/v1/echo", func(req *http.Request) {
		req.Header.Set("X-Supatype-Via", "mcp")
		req.Header.Set("X-Supatype-Mcp-Client", "c")
		req.Header.Set("X-Supatype-Mcp-Tool", "summarise_week")
		req.Header.Set("x-supatype-mcp-caller", "someone-else")
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	got, ok := r.lastHit()
	if !ok {
		t.Fatal("the function was not reached")
	}
	for name := range got.header {
		if strings.HasPrefix(strings.ToLower(name), "x-supatype-mcp-") || strings.EqualFold(name, "X-Supatype-Via") {
			t.Errorf("the function saw %s: %v", name, got.header[name])
		}
	}
}

func TestStrippingTheMarkersKeepsEveryOtherHeader(t *testing.T) {
	h := http.Header{}
	h.Set("X-Supatype-Via", "mcp")
	h.Set("X-Supatype-Mcp-Tool", "t")
	h.Set("X-Supatype-Mcp-Caller", "c")
	h.Set("X-Supatype-Tenant", "proj")
	h.Set("Authorization", "Bearer x")
	stripMCPMarkers(h)
	if len(h) != 2 || h.Get("X-Supatype-Tenant") != "proj" || h.Get("Authorization") == "" {
		t.Errorf("headers after = %v", h)
	}
}

// R6.3: the raw data API stays closed to a function the app MCP has no tool for.
func TestARawRPCCallWithAnAppTokenIsStillRefused(t *testing.T) {
	r := newToolRig(t, nil)
	rec := r.do(http.MethodPost, "/rest/v1/rpc/entity_impact", proven(signApp(t, appClaims()), testMCPKey, `{"entity_id":"11111111-1111-1111-1111-111111111111"}`))
	if rec.Code != http.StatusForbidden || bodyOf(rec.Body.Bytes())["error"] != "not_exposed" {
		t.Errorf("status %d %s, want 403 not_exposed", rec.Code, rec.Body)
	}
	if r.pool.acquired.Load() != 0 {
		t.Error("the refused call reached the database")
	}
}

// The route takes only a proven POST with a verified app bearer.
func TestTheToolRouteTakesOnlyAProvenPostFromAnAppToken(t *testing.T) {
	r := newToolRig(t, nil)
	token := signApp(t, appClaims())
	cases := map[string]func(*http.Request){
		"GET":                 func(req *http.Request) { req.Method = http.MethodGet; proven(token, testMCPKey, "")(req) },
		"no proof":            func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+token) },
		"the wrong proof key": proven(token, "another-gateway-key", `{}`),
		"a Studio audience":   proven(signApp(t, appClaims(withClaim("aud", []string{"https://proj-abc.example/mcp"}))), testMCPKey, `{}`),
		"no token":            proven("", testMCPKey, `{}`),
	}
	for name, mutate := range cases {
		rec := r.do(http.MethodPost, "/app-mcp/tools/summarise_week", mutate)
		if name == "GET" {
			rec = r.do(http.MethodGet, "/app-mcp/tools/summarise_week", mutate)
		}
		if rec.Code == http.StatusOK || len(r.worker.seen()) != 0 {
			t.Errorf("%s: status %d, function calls %d", name, rec.Code, len(r.worker.seen()))
		}
	}
}

func TestAnAppSessionThatEndedCannotCallATool(t *testing.T) {
	r := newToolRig(t, nil)
	r.sessions.ended = map[string]bool{appSessionID: true}
	rec := r.callTool(t, "summarise_week", `{}`)
	if rec.Code != http.StatusUnauthorized || len(r.worker.seen()) != 0 {
		t.Errorf("status %d, function calls %d", rec.Code, len(r.worker.seen()))
	}
}

// R3.3: a function's answer is read up to max_output_bytes plus one byte, so the MCP can tell it was cut.
func TestAFunctionToolAnswerIsCappedAndItsStatusPassedOn(t *testing.T) {
	r := newToolRig(t, nil)
	r.worker.status, r.worker.body = http.StatusTeapot, strings.Repeat("x", 5000)
	rec := r.callTool(t, "summarise_week", `{}`)
	if rec.Code != http.StatusTeapot || rec.Body.Len() != 1025 {
		t.Errorf("status %d, %d bytes, want 418 and 1025 (max_output_bytes 1024 plus one)", rec.Code, rec.Body.Len())
	}
	r.worker.status, r.worker.body = http.StatusOK, strings.Repeat("y", 1024)
	if rec := r.callTool(t, "summarise_week", `{}`); rec.Body.Len() != 1024 {
		t.Errorf("an answer exactly at the cap is %d bytes, want 1024", rec.Body.Len())
	}
}

func TestAFunctionThatCannotBeReachedIsAGatewayFailure(t *testing.T) {
	r := newToolRig(t, nil)
	r.worker.srv.Close()
	rec := r.callTool(t, "summarise_week", `{}`)
	if rec.Code != http.StatusBadGateway || bodyOf(rec.Body.Bytes())["error"] != "upstream_unavailable" {
		t.Errorf("status %d %s, want 502 upstream_unavailable", rec.Code, rec.Body)
	}
}

func TestAFunctionIsNotFollowedThroughARedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the redirect was followed, with the caller's token")
	}))
	defer other.Close()
	r := newToolRig(t, nil)
	r.worker.srv.Config.Handler = http.RedirectHandler(other.URL, http.StatusFound)
	rec := r.callTool(t, "summarise_week", `{}`)
	if rec.Code != http.StatusFound {
		t.Errorf("status %d, want the 302 passed on", rec.Code)
	}
}

// R5.2: a server with no transaction path lists no SQL tool and changes nothing else; with one it lists
// it. Neither answer says what runs a tool or who may call it.
func TestModelsListsToolsAndLeavesOutWhatTheServerCannotRun(t *testing.T) {
	names := func(rec *httptest.ResponseRecorder) []string {
		var out []string
		tools, _ := bodyOf(rec.Body.Bytes())["tools"].([]any)
		for _, tool := range tools {
			out = append(out, tool.(map[string]any)["name"].(string))
		}
		return out
	}
	list := func(a *appRig) *httptest.ResponseRecorder {
		return a.do(http.MethodGet, "/app-mcp/models", proven(signApp(t, appClaims()), testMCPKey, ""))
	}

	with := newToolRig(t, nil)
	rec := list(with.appRig)
	if got := strings.Join(names(rec), ","); got != "summarise_week,archive_done,admin_report,entity_impact,top_tasks" {
		t.Errorf("tools with a transaction path = %s", got)
	}
	for _, leak := range []string{"supatype_mcp", "summarise-week", `"backing"`, `"access"`, "logged_in"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("the answer tells the MCP %q", leak)
		}
	}

	m := toolManifest()
	without := newToolRigWith(t, m, newFunctionWorker(t), txwrite.New(txwrite.Config{}))
	if got := strings.Join(names(list(without)), ","); got != "summarise_week,archive_done,admin_report" {
		t.Errorf("tools with no transaction path = %s, want the function tools only", got)
	}

	off := newToolRig(t, func(m *proxy.RouteManifest) {
		m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{"archive_done": {All: true}, "top_tasks": {All: true}}
	})
	if got := strings.Join(names(list(off.appRig)), ","); got != "summarise_week,admin_report,entity_impact" {
		t.Errorf("tools with two switched off = %s", got)
	}
}

// A SQL tool on a server whose transaction path is off answers 503, and the function is never named.
func TestASQLToolWithNoTransactionPathIsUnavailable(t *testing.T) {
	a := newToolRigWith(t, toolManifest(), newFunctionWorker(t), txwrite.New(txwrite.Config{}))
	rec := a.callTool(t, "entity_impact", `{"entity_id":"11111111-1111-1111-1111-111111111111"}`)
	if rec.Code != http.StatusServiceUnavailable || bodyOf(rec.Body.Bytes())["error"] != txwrite.CodeUnavailable {
		t.Errorf("status %d %s, want 503 tx_path_unavailable", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "supatype_mcp") {
		t.Errorf("the answer names the function: %s", rec.Body)
	}
}

// A call that passes every check reaches the database, and only then.
func TestAValidSQLToolCallReachesTheDatabase(t *testing.T) {
	r := newToolRig(t, nil)
	rec := r.callTool(t, "entity_impact", `{"entity_id":"11111111-1111-1111-1111-111111111111"}`)
	if r.pool.acquired.Load() != 1 {
		t.Errorf("database connections = %d, want 1 (status %d %s)", r.pool.acquired.Load(), rec.Code, rec.Body)
	}
	if rec.Code != http.StatusBadRequest || bodyOf(rec.Body.Bytes())["error"] != txwrite.CodeToolFailed {
		t.Errorf("status %d %s", rec.Code, rec.Body)
	}
}

func TestASQLToolNamingAnotherSchemaIsNeverRun(t *testing.T) {
	for _, fn := range []string{"public.drop_everything", "supatype_mcp", "supatype_mcp.", "supatype_mcp.a.b", "pg_catalog.pg_sleep"} {
		r := newToolRig(t, func(m *proxy.RouteManifest) { m.MCPApp.Tools[3].Backing.Function = fn })
		rec := r.callTool(t, "entity_impact", `{"entity_id":"11111111-1111-1111-1111-111111111111"}`)
		if rec.Code != http.StatusInternalServerError || r.pool.acquired.Load() != 0 {
			t.Errorf("%q: status %d, database connections %d, want 500 and none", fn, rec.Code, r.pool.acquired.Load())
		}
	}
}

func TestToolErrorsAreAnsweredAsDesign37Says(t *testing.T) {
	cases := []struct {
		err    *txwrite.Error
		status int
		body   string
		retry  string
	}{
		{&txwrite.Error{Status: 503, Code: txwrite.CodeBusy, RetryAfter: 1}, 503, `{"error":"busy"}`, "1"},
		{&txwrite.Error{Status: 504, Code: txwrite.CodeTimeout}, 504, `{"error":"timeout"}`, ""},
		{&txwrite.Error{Status: 400, Code: txwrite.CodeToolFailed, Message: "boom", Key: "k"}, 400, `{"error":"tool_failed","message":"boom"}`, ""},
		{&txwrite.Error{Status: 403, Code: txwrite.CodeForbidden, Message: "detail with a value"}, 403, `{"error":"forbidden"}`, ""},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		writeToolTxError(rec, c.err)
		if rec.Code != c.status || strings.TrimSpace(rec.Body.String()) != c.body || rec.Header().Get("Retry-After") != c.retry {
			t.Errorf("%s: %d %s retry %q", c.err.Code, rec.Code, rec.Body, rec.Header().Get("Retry-After"))
		}
	}
}

func TestTheToolPathIsOneSegmentOfAName(t *testing.T) {
	for path, want := range map[string]bool{
		"/app-mcp/tools/summarise_week": true, "/app-mcp/tools/": false, "/app-mcp/tools/a/b": false,
		"/app-mcp/tools/..": false, "/app-mcp/tools/.": false, "/app-mcp/tools/a%2fb": false, "/app-mcp/tools/a\\b": false,
		"/app-mcp/toolsx/a": false, "/app-mcp/tools": false,
	} {
		if got := isAppToolPath(path); got != want {
			t.Errorf("isAppToolPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestInputCheckingKeepsWhatItHandsBackRaw(t *testing.T) {
	s, err := parseToolSchema(json.RawMessage(`{"type":"object","properties":{"a":{"type":"number"},"b":{"type":"array","items":{"type":"integer"}}},"required":["a"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	args, bad := checkToolInput([]byte(` {"a": 1.50, "b": [1, 2.0, 3]} `), s)
	if bad != nil || string(args["a"]) != "1.50" || string(args["b"]) != `[1, 2.0, 3]` {
		t.Errorf("args = %v, bad = %v", args, bad)
	}
	if _, bad := checkToolInput(nil, toolSchema{Type: "object"}); bad != nil {
		t.Errorf("an empty body is the empty object, got %v", bad)
	}
	if _, bad := checkToolInput([]byte(`{"x":1}`), toolSchema{Type: "object", AdditionalProperties: new(bool)}); bad == nil || bad.path != "x" {
		t.Errorf("an unknown argument was let through: %v", bad)
	}
	if _, err := parseToolSchema(json.RawMessage(`[`)); err == nil {
		t.Error("an unreadable schema was accepted")
	}
	if got := jsonDepth([]byte(`{"a":"}]{[","b":[[1]]}`)); got != 3 {
		t.Errorf("depth = %d, want 3, brackets inside strings do not count", got)
	}
}

func TestAMisconfiguredToolIsAGatewayFault(t *testing.T) {
	r := newToolRig(t, func(m *proxy.RouteManifest) {
		m.MCPApp.Tools[0].Input = json.RawMessage(`[`)
		m.MCPApp.Tools[1].Backing.Kind = "wasm"
	})
	for _, name := range []string{"summarise_week", "archive_done"} {
		rec := r.callTool(t, name, `{}`)
		if rec.Code != http.StatusInternalServerError || bodyOf(rec.Body.Bytes())["error"] != "tool_misconfigured" {
			t.Errorf("%s: status %d %s", name, rec.Code, rec.Body)
		}
	}
}

func TestAFunctionToolWithTheFunctionsServiceOffIsUnavailable(t *testing.T) {
	r := newToolRig(t, func(m *proxy.RouteManifest) {
		m.Services = proxy.SwitchesOf(map[string]bool{proxy.ServiceFunctions: false})
	})
	rec := r.callTool(t, "summarise_week", `{}`)
	if rec.Code != http.StatusServiceUnavailable || len(r.worker.seen()) != 0 {
		t.Errorf("status %d %s, function calls %d", rec.Code, rec.Body, len(r.worker.seen()))
	}
}

func TestFitRowsMakesRoomForTheArrayItself(t *testing.T) {
	row := func(n int) json.RawMessage { return json.RawMessage(strings.Repeat("x", n)) }
	cases := []struct {
		name    string
		rows    []json.RawMessage
		max     int
		kept    int
		dropped bool
	}{
		{"none", nil, 10, 0, false},
		{"exactly the cap", []json.RawMessage{row(4), row(4)}, 11, 2, false},
		{"one byte over", []json.RawMessage{row(4), row(4)}, 10, 1, true},
		{"nothing fits", []json.RawMessage{row(20)}, 10, 0, true},
	}
	for _, c := range cases {
		kept, dropped := fitRows(c.rows, c.max)
		if len(kept) != c.kept || dropped != c.dropped || len(joinRows(kept)) > max(c.max, 2) {
			t.Errorf("%s: kept %d dropped %v (%d bytes), want %d %v within %d", c.name, len(kept), dropped, len(joinRows(kept)), c.kept, c.dropped, c.max)
		}
	}
}

func TestNestingJustWithinTheLimitIsAccepted(t *testing.T) {
	open := true
	free := toolSchema{Type: "object", AdditionalProperties: &open}
	if _, bad := checkToolInput([]byte(`{"a":[[[[[[[1]]]]]]]}`), free); bad != nil {
		t.Errorf("eight levels were refused: %v", bad)
	}
	if _, bad := checkToolInput([]byte(`{"a":[[[[[[[[1]]]]]]]]}`), free); bad == nil {
		t.Error("nine levels were accepted")
	}
}

// A function that never answers is given up on at the client's timeout and answered 504, with the caller's
// connection freed. The test injects a short timeout where the route uses toolFunctionTimeout.
func TestAFunctionThatNeverAnswersTimesOut(t *testing.T) {
	// The same budget as a bulk or SQL tool, which ends before the MCP's 15s data timeout (review M4).
	if toolFunctionTimeout != 13*time.Second || toolFunctionTimeout != txwrite.DefaultBudget().Total || toolFunctionTimeout >= 15*time.Second {
		t.Fatalf("toolFunctionTimeout = %v, want 13s: the budget of every other tool call, under the MCP's 15s", toolFunctionTimeout)
	}
	release := make(chan struct{})
	stub := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
	}))
	defer stub.Close()
	defer close(release)
	m := toolManifest()
	a := &appMCP{
		cfg:         &config.Config{FunctionsWorkerURL: stub.URL},
		manifestFor: func(*http.Request) *proxy.RouteManifest { return m },
		toolHTTP:    &http.Client{Timeout: 150 * time.Millisecond},
	}
	req := httptest.NewRequest(http.MethodPost, "/app-mcp/tools/summarise_week", nil)
	rec := httptest.NewRecorder()
	start := time.Now()
	a.callFunction(rec, toolCall{tool: m.MCPApp.Tools[0], token: "t", body: []byte(`{}`), req: req})
	if rec.Code != http.StatusGatewayTimeout || bodyOf(rec.Body.Bytes())["error"] != "timeout" || time.Since(start) > 3*time.Second {
		t.Errorf("status %d %s after %v, want 504 timeout quickly", rec.Code, rec.Body, time.Since(start))
	}
}
