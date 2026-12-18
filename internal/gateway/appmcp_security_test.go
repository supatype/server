package gateway

import (
	"github.com/supatype/server/internal/jwtsecret"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
)

func tokenClaims(t *testing.T, bearer string) jwt.MapClaims {
	t.Helper()
	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(bearer, claims, func(*jwt.Token) (any, error) { return []byte(testJWTSecret), nil }, jwt.WithValidMethods([]string{"HS256"})); err != nil {
		t.Fatalf("the token does not verify: %v", err)
	}
	return claims
}

// H1: the token a function is called with names the tool the gateway judged and the caller's MCP scopes, and
// a token claim a caller sent in its own token does not change either.
func TestAFunctionIsCalledWithATokenNamingItsToolAndScopes(t *testing.T) {
	r := newToolRig(t, nil)
	rec := r.callToolAs(t, "summarise_week", `{}`, signApp(t, appClaims(
		withScope("mcp:read mcp:write"),
		func(c jwt.MapClaims) {
			c[studioauth.AppMCPToolClaim] = "admin_report"
			c[studioauth.AppMCPScopesClaim] = []string{"mcp:admin"}
		},
	)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	seen := r.worker.seen()
	if len(seen) != 1 {
		t.Fatalf("function calls = %d, want 1", len(seen))
	}
	claims := tokenClaims(t, strings.TrimPrefix(seen[0].header.Get("Authorization"), "Bearer "))
	if claims[studioauth.AppMCPToolClaim] != "summarise_week" {
		t.Errorf("tool claim = %v, want summarise_week", claims[studioauth.AppMCPToolClaim])
	}
	scopes, _ := claims[studioauth.AppMCPScopesClaim].([]any)
	if len(scopes) != 2 || scopes[0] != "mcp:read" || scopes[1] != "mcp:write" {
		t.Errorf("scopes = %v, want the grant's own and not the caller's claim", claims[studioauth.AppMCPScopesClaim])
	}
	if seen[0].header.Get("X-Supatype-Mcp-Tool") != "summarise_week" {
		t.Errorf("the tool header = %q", seen[0].header.Get("X-Supatype-Mcp-Tool"))
	}
}

// H1: only a function tool's token names a tool. The token a SQL tool becomes request.jwt.claims from, and
// the one every data call is made with, are the user's own claims.
func TestOnlyAFunctionToolTokenNamesATool(t *testing.T) {
	a := &appMCP{secret: testJWTSecret, verify: jwtsecret.Just(testJWTSecret), wantAud: "authenticated", now: time.Now}
	caller := appCaller{claims: jwt.MapClaims{"sub": "u1", "role": "authenticated", "exp": time.Now().Add(time.Hour).Unix()}, scopes: []string{"mcp:read"}}
	for kind, wantClaim := range map[string]bool{proxy.ToolBackingFunction: true, proxy.ToolBackingSQL: false} {
		token, err := a.mintToolToken(proxy.AppMCPTool{Name: "t", Backing: proxy.AppMCPToolBacking{Kind: kind}}, caller)
		if err != nil {
			t.Fatal(err)
		}
		_, has := tokenClaims(t, token)[studioauth.AppMCPToolClaim]
		if has != wantClaim {
			t.Errorf("%s tool: tool claim present = %v, want %v", kind, has, wantClaim)
		}
	}
}

// H1: a function tool runs as the signed-in user and calls the data API with the bearer it was given. The
// tool claim in that token is inert there: the call is let through with the token as it is, while a token
// carrying any other reserved claim, or a look-alike of this one, is still refused.
func TestTheToolClaimIsInertOnTheDataPlaneAndEveryOtherReservedClaimIsRefused(t *testing.T) {
	r := newRig(t, "dev")
	sign := func(extra map[string]any) string {
		claims := jwt.MapClaims{"sub": "u1", "role": "authenticated", "aud": "authenticated", "exp": time.Now().Add(time.Hour).Unix()}
		for k, v := range extra {
			claims[k] = v
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(testJWTSecret))
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	minted, err := studioauth.MintAppMCPToolToken(testJWTSecret, "authenticated",
		jwt.MapClaims{"sub": "u1", "role": "authenticated", "exp": time.Now().Add(time.Hour).Unix()}, "refund_order", []string{"mcp:read"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/functions/v1/echo", "/rest/v1/task"} {
		rec := r.do(http.MethodPost, path, func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+minted) })
		if rec.Code == http.StatusUnauthorized {
			t.Errorf("%s: a minted function-tool token was refused: %s", path, rec.Body)
		}
		got, ok := r.lastHit()
		if !ok || got.header.Get("Authorization") != "Bearer "+minted {
			t.Errorf("%s: the upstream did not get the token as it was (reached %v)", path, ok)
		}
		for name, extra := range map[string]map[string]any{
			"another reserved claim":   {"supatype_studio": "read"},
			"both":                     {studioauth.AppMCPToolClaim: "t", "supatype_studio": "read"},
			"an upper case look-alike": {"SUPATYPE_MCP_TOOL": "t"},
			"a longer name":            {"supatype_mcp_tool_x": "t"},
		} {
			rec := r.do(http.MethodPost, path, func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+sign(extra)) })
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "reserved_claim") {
				t.Errorf("%s with %s: %d %s, want 401 reserved_claim", path, name, rec.Code, rec.Body)
			}
		}
	}
}

// L1, M6: whatever a client sends in an X-Supatype-Mcp-* header, the proof included, is gone before any
// route sees it, whichever route it is. The two routes that take no bearer check the proof themselves, so
// they keep it.
func TestTheGuardStripsEveryMCPHeaderOnEveryRoute(t *testing.T) {
	g := tokenGuard{want: "authenticated", secrets: jwtsecret.Just(testJWTSecret), now: time.Now}
	var seen http.Header
	h := g.middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = r.Header.Clone() }))
	kept := map[string]bool{"/app-mcp/auth/key": true, "/app-mcp/origins": true}
	for _, path := range []string{
		"/functions/v1/echo", "/storage/v1/object/b/o", "/rest/v1/task", "/graphql/v1", "/realtime/v1/x", "/auth/v1/user",
		"/app-mcp/tools/echo", "/app-mcp/bulk/task", "/app-mcp/models", "/studio/models", "/", "/app-mcp/auth/key", "/app-mcp/origins",
	} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		for _, name := range []string{"X-Supatype-Mcp-Tool", "X-Supatype-Mcp-Client", "X-Supatype-Mcp-Caller", "x-supatype-mcp-anything", "X-Supatype-Via", mcpproof.Header} {
			req.Header.Set(name, "forged")
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
		for name := range seen {
			canonical := http.CanonicalHeaderKey(name)
			isProof := canonical == http.CanonicalHeaderKey(mcpproof.Header)
			switch {
			case isProof && kept[path]:
			case isProof, strings.HasPrefix(canonical, mcpHeaderPrefix), canonical == http.CanonicalHeaderKey(viaHeader):
				t.Errorf("%s: %s reached the route", path, name)
			}
		}
		if kept[path] && seen.Get(mcpproof.Header) == "" {
			t.Errorf("%s checks the proof itself and must keep it", path)
		}
	}
}

// L1, end to end: a proof header a client sends to a function does not reach it.
func TestAProofHeaderSentToAFunctionDoesNotReachIt(t *testing.T) {
	r := newRig(t, "dev")
	rec := r.do(http.MethodPost, "/functions/v1/echo", func(req *http.Request) { req.Header.Set(mcpproof.Header, "t=1;sig=x") })
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	got, ok := r.lastHit()
	if !ok {
		t.Fatal("the function was not reached")
	}
	if v := got.header.Get(mcpproof.Header); v != "" {
		t.Errorf("the function saw the proof header %q", v)
	}
}

// M6: the one executor the bulk route and the SQL tool route both run on is built with the project's
// validators and hooks. Built without them a bulk write would skip every rule the REST path enforces, and
// no test that runs on fakes would notice.
func TestTheOneTransactionPathIsBuiltWithHooksForBulkAndSQLTools(t *testing.T) {
	d := &Deps{Config: &config.Config{}}
	ex := d.txExecutor()
	if !ex.HooksWired() {
		t.Fatal("the executor is built without the project's hooks")
	}
	if d.txExecutor() != ex {
		t.Error("the executor is built more than once")
	}
	a := d.appMCP()
	if a.writes() != ex {
		t.Error("the app MCP routes (bulk and SQL tools) do not run on the Deps executor")
	}
	if (&Deps{Config: &config.Config{}, TxWrite: ex}).txExecutor() != ex {
		t.Error("an executor given to Deps is replaced")
	}
}

// L5: a manifest that asks for more output than the ceiling, or for none, is read to the ceiling or the
// default. A function's answer is never buffered past it.
func TestAToolOutputCapIsKeptWithinTheCeiling(t *testing.T) {
	for cap, want := range map[int]int{0: 131072, -5: 131072, 1: 1, 1000: 1000, 131072: 131072, 1 << 30: 131072} {
		if got := (toolCall{tool: proxy.AppMCPTool{MaxOutputBytes: cap}}).maxOutput(); got != want {
			t.Errorf("max_output_bytes %d is read to %d, want %d", cap, got, want)
		}
	}
	r := newToolRig(t, func(m *proxy.RouteManifest) {
		for i := range m.MCPApp.Tools {
			m.MCPApp.Tools[i].MaxOutputBytes = 1 << 30
		}
	})
	r.worker.body = strings.Repeat("x", 400_000)
	rec := r.callTool(t, "summarise_week", `{}`)
	if rec.Code != http.StatusOK || rec.Body.Len() > 131072+1 {
		t.Errorf("status %d, %d bytes answered for a tool that asked for a gigabyte, want at most the ceiling", rec.Code, rec.Body.Len())
	}
}

// A caller whose role is not the end user's cannot be minted a tool token: the call is refused, and the
// function is not reached.
func TestAToolCallByAnotherRoleIsRefusedBeforeTheFunction(t *testing.T) {
	r := newToolRig(t, nil)
	rec := r.callTool(t, "summarise_week", `{}`, func(c jwt.MapClaims) { c["role"] = "service_role" })
	if rec.Code != http.StatusForbidden || len(r.worker.seen()) != 0 {
		t.Errorf("status %d %s, function calls %d, want 403 and none", rec.Code, rec.Body, len(r.worker.seen()))
	}
}

// The input checks on values and shapes a tool's schema can leave open.
func TestToolInputChecksTheShapesASchemaLeavesOpen(t *testing.T) {
	yes := true
	open := toolSchema{AdditionalProperties: &yes}
	list := toolSchema{Type: "array"}
	when := toolSchema{Type: "string", Format: "date-time"}
	for name, c := range map[string]struct {
		body   string
		schema toolSchema
		bad    string
	}{
		"a body that is not an object":       {`[1]`, open, "the arguments must be an object"},
		"a list with no item schema":         {`[1,"a",null,true,{"a":1}]`, list, "the arguments must be an object"},
		"a date and time":                    {`"2026-12-01T09:00:00Z"`, when, "the arguments must be an object"},
		"a date and time that is not one":    {`"yesterday"`, when, "must be a date and time"},
		"an escaped quote does not end text": {`{"a":"\"{[","b":{"c":1}}`, open, ""},
	} {
		_, err := checkToolInput([]byte(c.body), c.schema)
		switch {
		case c.bad == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case c.bad != "" && (err == nil || !strings.Contains(err.message, c.bad)):
			t.Errorf("%s: got %v, want %q", name, err, c.bad)
		}
	}
	if depth := jsonDepth([]byte(`{"a":"\\\"{[[[","b":[1]}`)); depth != 2 {
		t.Errorf("depth = %d, want 2: brackets inside a string, escaped quotes and backslashes do not count", depth)
	}
	for in, want := range map[string]string{`{}`: "object", `[]`: "array", `"x"`: "string", `true`: "boolean", `false`: "boolean", `null`: "null", `-1.5`: "number"} {
		if got := kindOf([]byte(in)); got != want {
			t.Errorf("kindOf(%s) = %s, want %s", in, got, want)
		}
	}
	if msg := (&inputError{path: "a.b", message: "is wrong"}).Error(); msg != "a.b: is wrong" {
		t.Errorf("message = %q", msg)
	}
	if joinPath("a", "b") != "a.b" || joinPath("", "b") != "b" {
		t.Error("joinPath")
	}
	typeless := toolSchema{Properties: map[string]toolSchema{"free": {AdditionalProperties: &yes}}}
	if _, err := checkToolInput([]byte(`{"free":{"x":[1]}}`), typeless); err != nil {
		t.Errorf("a property with no type takes anything: %v", err)
	}
}

// A tool whose function the tenant has not registered is a 404, and a gateway with no worker to ask is a
// 502: the first is the caller asking for what does not exist, the second is ours.
func TestAFunctionTargetThatCannotBeResolvedIsAnswered(t *testing.T) {
	for name, c := range map[string]struct {
		workers map[string]string
		status  int
		code    string
	}{
		"a tenant that routes per function and has not this one": {map[string]string{"other": "http://127.0.0.1:1"}, http.StatusNotFound, "function_not_found"},
		"no functions worker at all":                             {nil, http.StatusBadGateway, "upstream_unavailable"},
	} {
		m := &proxy.RouteManifest{Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceFunctions: true}), FunctionWorkerURLs: c.workers}
		a := &appMCP{cfg: &config.Config{}, manifestFor: func(*http.Request) *proxy.RouteManifest { return m }}
		rec := httptest.NewRecorder()
		if _, ok := a.functionTarget(rec, httptest.NewRequest(http.MethodPost, "/app-mcp/tools/x", nil), "summarise-week"); ok {
			t.Errorf("%s: a target was found", name)
		}
		if rec.Code != c.status || bodyOf(rec.Body.Bytes())["error"] != c.code {
			t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body, c.status, c.code)
		}
	}
}

// A tool whose schema the manifest carries badly is ours to answer, and a call with no body gives the
// function an empty object.
func TestAToolWithABrokenSchemaIsMisconfiguredAndAnEmptyBodyIsAnEmptyObject(t *testing.T) {
	r := newToolRig(t, func(m *proxy.RouteManifest) {
		for i := range m.MCPApp.Tools {
			if m.MCPApp.Tools[i].Name == "top_tasks" {
				m.MCPApp.Tools[i].Input = []byte(`{not json`)
			}
		}
	})
	rec := r.callTool(t, "top_tasks", `{"n":1}`)
	if rec.Code != http.StatusInternalServerError || bodyOf(rec.Body.Bytes())["error"] != "tool_misconfigured" {
		t.Errorf("status %d %s, want 500 tool_misconfigured", rec.Code, rec.Body)
	}
	if rec := r.callTool(t, "summarise_week", ``); rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	if seen := r.worker.seen(); len(seen) != 1 || seen[0].body != "{}" {
		t.Errorf("the function was sent %+v, want an empty object", seen)
	}
}
