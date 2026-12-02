package gateway

import (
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
	a := &appMCP{secret: testJWTSecret, wantAud: "authenticated", now: time.Now}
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

// H1: a client cannot get the claim into a token the data plane or a function accepts. A token carrying it
// is refused on the routes into functions and the data API, as any reserved claim is.
func TestATokenCarryingTheToolClaimIsRefusedOnTheDataPlane(t *testing.T) {
	r := newRig(t, "dev")
	forged, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "u1", "role": "authenticated", "aud": "authenticated", "exp": time.Now().Add(time.Hour).Unix(),
		studioauth.AppMCPToolClaim: "refund_order",
	}).SignedString([]byte(testJWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/functions/v1/echo", "/rest/v1/task", "/storage/v1/object/b/o"} {
		rec := r.do(http.MethodPost, path, func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+forged) })
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "reserved_claim") {
			t.Errorf("%s: %d %s, want 401 reserved_claim", path, rec.Code, rec.Body)
		}
	}
}

// L1, M6: whatever a client sends in an X-Supatype-Mcp-* header, the proof included, is gone before any
// route sees it, whichever route it is. The two routes that take no bearer check the proof themselves, so
// they keep it.
func TestTheGuardStripsEveryMCPHeaderOnEveryRoute(t *testing.T) {
	g := tokenGuard{want: "authenticated", secret: testJWTSecret, now: time.Now}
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
