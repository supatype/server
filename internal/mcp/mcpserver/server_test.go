package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/studioauth"
)

type recordingAuditor struct {
	mu      sync.Mutex
	entries []AuditEntry
}

func (r *recordingAuditor) Record(e AuditEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, e)
}

func (r *recordingAuditor) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

func testModels() StaticSchemaSource {
	return StaticSchemaSource{
		{ModelSummary: ModelSummary{Name: "post"}, Fields: []FieldSummary{{Name: "title", Type: "text", Required: true}}},
		{ModelSummary: ModelSummary{Name: "author"}},
	}
}

// testDeps is a header-tenancy service whose gateways are the fake's.
func testDeps(g *fakeGateway, aud *recordingAuditor) Deps {
	return Deps{
		Tenancy:  g.tenancy(),
		Verifier: GatewayVerifier{Upstream: HTTPUpstream{Timeout: 2 * time.Second}},
		Schema:   testModels(),
		Audit:    aud,
	}
}

func testServer(t *testing.T, d Deps) *httptest.Server {
	t.Helper()
	h, err := Handler(d)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	srv := httptest.NewServer(onPlatformHost(d, h))
	t.Cleanup(srv.Close)
	return srv
}

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

// post sends an MCP request with the headers given, as a client behind Kong would.
func post(t *testing.T, url, authorization string, h http.Header) *http.Response {
	t.Helper()
	return postBody(t, url, authorization, h, initializeBody)
}

func postBody(t *testing.T, url, authorization string, h http.Header, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, vs := range h {
		req.Header[k] = vs
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func challengeFor(tenant Tenant) string {
	return `Bearer resource_metadata="` + projectOf(tenant).MetadataURL() + `", scope="profile email phone"`
}

type metadataDoc struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	BearerMethods        []string `json:"bearer_methods_supported"`
	ScopesSupported      []string `json:"scopes_supported"`
}

func getMetadata(t *testing.T, url string, tenant Tenant) (int, metadataDoc) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if tenant != "" {
		req.Header.Set(modes.TenantHeader, string(tenant))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var doc metadataDoc
	_ = json.NewDecoder(resp.Body).Decode(&doc)
	return resp.StatusCode, doc
}

func TestProtectedResourceMetadataIsPerTenant(t *testing.T) {
	g := newFakeGateway(t, nil)
	srv := testServer(t, testDeps(g, &recordingAuditor{}))
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		for _, tenant := range []Tenant{testTenant, otherTenant} {
			status, doc := getMetadata(t, srv.URL+path, tenant)
			p := projectOf(tenant)
			if status != http.StatusOK || doc.Resource != p.Resource() {
				t.Fatalf("%s %s: status %d resource %q", path, tenant, status, doc.Resource)
			}
			if len(doc.AuthorizationServers) != 1 || doc.AuthorizationServers[0] != p.Issuer {
				t.Fatalf("%s %s: authorization_servers = %v", path, tenant, doc.AuthorizationServers)
			}
			if strings.Join(doc.ScopesSupported, " ") != "profile email phone" {
				t.Fatalf("%s: scopes_supported = %v", path, doc.ScopesSupported)
			}
			if len(doc.BearerMethods) != 1 || doc.BearerMethods[0] != "header" {
				t.Fatalf("%s: bearer methods = %v", path, doc.BearerMethods)
			}
		}
		if status, _ := getMetadata(t, srv.URL+path, ""); status != http.StatusBadRequest {
			t.Fatalf("%s with no tenant: status %d, want 400", path, status)
		}
	}
	if n := g.callCount(); n != 0 {
		t.Fatalf("metadata is public and must not call a gateway, made %d calls", n)
	}
}

func TestFixedTenancyMetadataIgnoresTheHeader(t *testing.T) {
	d := testDeps(newFakeGateway(t, nil), &recordingAuditor{})
	d.Tenancy = FixedTenancy(projectOf(testTenant))
	srv := testServer(t, d)
	status, doc := getMetadata(t, srv.URL+"/.well-known/oauth-protected-resource/mcp", otherTenant)
	if status != http.StatusOK || doc.Resource != projectOf(testTenant).Resource() {
		t.Fatalf("status %d resource %q, want the fixed project's", status, doc.Resource)
	}
}

func TestMetadataURLIsPathSuffixed(t *testing.T) {
	got := projectOf(testTenant).MetadataURL()
	want := "https://proj1.example.test/.well-known/oauth-protected-resource/mcp"
	if got != want {
		t.Fatalf("MetadataURL = %q, want %q", got, want)
	}
}

func TestUnauthenticatedGets401WithChallenge(t *testing.T) {
	g := newFakeGateway(t, nil)
	srv := testServer(t, testDeps(g, &recordingAuditor{}))
	cases := map[string]string{"no header": "", "garbage token": "Bearer not-a-jwt", "basic": "Basic dTpw"}
	for name, header := range cases {
		t.Run(name, func(t *testing.T) {
			resp := post(t, srv.URL+MCPPath, header, kongHeaders(testTenant))
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", resp.StatusCode)
			}
			if got := resp.Header.Get("WWW-Authenticate"); got != challengeFor(testTenant) {
				t.Fatalf("WWW-Authenticate = %q, want %q", got, challengeFor(testTenant))
			}
		})
	}
	if n := g.callCount(); n != 0 {
		t.Fatalf("a request with no usable token must not reach a gateway, made %d calls", n)
	}
}

// Expiry and the token's claims are checked before the gateway is asked, so an
// expired token is a 401 the client refreshes on, not the gateway's 403.
func TestBadClaimsGet401WithoutAGatewayCall(t *testing.T) {
	g := newFakeGateway(t, map[string]string{"proj1/u1": "admin"})
	srv := testServer(t, testDeps(g, &recordingAuditor{}))
	mutate := map[string]func(c jwt.MapClaims){
		"expired":        func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Minute).Unix() },
		"no expiry":      func(c jwt.MapClaims) { delete(c, "exp") },
		"api audience":   func(c jwt.MapClaims) { c["aud"] = "authenticated" },
		"other resource": func(c jwt.MapClaims) { c["aud"] = "https://other.example.test/mcp" },
		"no audience":    func(c jwt.MapClaims) { delete(c, "aud") },
		"wrong issuer":   func(c jwt.MapClaims) { c["iss"] = "https://proj2.example.test/auth/v1" },
		"no subject":     func(c jwt.MapClaims) { c["sub"] = " " },
	}
	for name, m := range mutate {
		t.Run(name, func(t *testing.T) {
			claims := claimsFor(testTenant, "u1")
			m(claims)
			resp := post(t, srv.URL+MCPPath, "Bearer "+sign(t, testTenant, claims), kongHeaders(testTenant))
			if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != challengeFor(testTenant) {
				t.Fatalf("status %d challenge %q, want 401 with the challenge", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
			}
		})
	}
	if n := g.callCount(); n != 0 {
		t.Fatalf("bad claims must be refused before the gateway is asked, made %d calls", n)
	}
}

func TestGatewayRefusedTokenIs401WithChallenge(t *testing.T) {
	g := newFakeGateway(t, map[string]string{"proj1/u1": "admin"})
	srv := testServer(t, testDeps(g, &recordingAuditor{}))
	// Right claims, wrong key: only the gateway can tell.
	forged := sign(t, otherTenant, claimsFor(testTenant, "u1"))
	resp := post(t, srv.URL+MCPPath, "Bearer "+forged, kongHeaders(testTenant))
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != challengeFor(testTenant) {
		t.Fatalf("status %d challenge %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
}

func TestMissingOrBadTenantIs400(t *testing.T) {
	g := newFakeGateway(t, map[string]string{"proj1/u1": "admin"})
	srv := testServer(t, testDeps(g, &recordingAuditor{}))
	tok := "Bearer " + mintFor(t, testTenant, "u1")
	for name, h := range map[string]http.Header{
		"none":       {},
		"uppercase":  {modes.TenantHeader: {"Proj1"}},
		"traversal":  {modes.TenantHeader: {"../proj1"}},
		"host chars": {modes.TenantHeader: {"proj1.evil.test"}},
	} {
		if resp := post(t, srv.URL+MCPPath, tok, h); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", name, resp.StatusCode)
		}
	}
	if n := g.callCount(); n != 0 {
		t.Fatalf("an unusable tenant must not reach a gateway, made %d calls", n)
	}
}

func TestNonMemberIs403(t *testing.T) {
	g := newFakeGateway(t, map[string]string{})
	srv := testServer(t, testDeps(g, &recordingAuditor{}))
	resp := post(t, srv.URL+MCPPath, "Bearer "+mintFor(t, testTenant, "stranger"), kongHeaders(testTenant))
	var body map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != http.StatusForbidden || body["error"] != "not_a_member" {
		t.Fatalf("status = %d body %v, want 403 not_a_member", resp.StatusCode, body)
	}
}

func TestGatewayFailureFailsClosed(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusNotFound} {
		g := newFakeGateway(t, map[string]string{"proj1/u1": "admin"})
		g.force = status
		srv := testServer(t, testDeps(g, &recordingAuditor{}))
		resp := post(t, srv.URL+MCPPath, "Bearer "+mintFor(t, testTenant, "u1"), kongHeaders(testTenant))
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("gateway %d: status = %d, want 503", status, resp.StatusCode)
		}
	}
	d := testDeps(newFakeGateway(t, nil), &recordingAuditor{})
	d.Tenancy = HeaderTenancy{OriginTemplate: originTemplate, GatewayTemplate: "http://127.0.0.1:1/{tenant}"}
	srv := testServer(t, d)
	resp := post(t, srv.URL+MCPPath, "Bearer "+mintFor(t, testTenant, "u1"), kongHeaders(testTenant))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unreachable gateway: status = %d, want 503", resp.StatusCode)
	}
}

func TestHealth(t *testing.T) {
	srv := testServer(t, testDeps(newFakeGateway(t, nil), &recordingAuditor{}))
	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestHandlerRequiresItsDependencies(t *testing.T) {
	if _, err := Handler(Deps{Audit: &recordingAuditor{}}); err == nil {
		t.Fatal("a handler with no tenancy or verifier must not be built")
	}
}

// headerTransport adds fixed headers to every request an MCP client makes.
type headerTransport http.Header

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, vs := range h {
		r.Header[k] = vs
	}
	return http.DefaultTransport.RoundTrip(r)
}

// connect opens an MCP session to srv as sub in the tenant, through Kong.
func connect(t *testing.T, srv *httptest.Server, tenant Tenant, sub string) *sdk.ClientSession {
	t.Helper()
	h := kongHeaders(tenant)
	h.Set("Authorization", "Bearer "+mintFor(t, tenant, sub))
	return connectWithClient(t, srv, &http.Client{Transport: headerTransport(h)})
}

func connectWithClient(t *testing.T, srv *httptest.Server, hc *http.Client) *sdk.ClientSession {
	t.Helper()
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint: srv.URL + MCPPath, HTTPClient: hc, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func toolNames(t *testing.T, cs *sdk.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestToolListFilteredByCapability(t *testing.T) {
	g := newFakeGateway(t, map[string]string{"proj1/u-admin": "admin", "proj1/u-viewer": "viewer"})
	srv := testServer(t, testDeps(g, &recordingAuditor{}))

	got := toolNames(t, connect(t, srv, testTenant, "u-admin"))
	if len(got) != len(toolSpecs) {
		t.Fatalf("admin tools = %v, want all %d", got, len(toolSpecs))
	}
	for _, name := range got {
		if strings.ContainsAny(name, "-. ") {
			t.Fatalf("tool name %q must use underscores only", name)
		}
	}
}

// The capability set is the gateway's answer, not one this service derives
// from the role name.
func TestCapabilityComesFromTheGateway(t *testing.T) {
	g := newFakeGateway(t, map[string]string{"proj1/u1": "admin"})
	g.perms["admin"] = permsOnly(t, "viewer")
	srv := testServer(t, testDeps(g, &recordingAuditor{}))
	for _, name := range toolNames(t, connect(t, srv, testTenant, "u1")) {
		if name == "create_record" {
			t.Fatal("the gateway answered a read-only capability set, so no write tool may show")
		}
	}
}

func permsOnly(t *testing.T, role string) studioauth.StudioPermissions {
	t.Helper()
	p, ok := permsFor(role)
	if !ok {
		t.Fatalf("unknown role %q", role)
	}
	return p
}

func TestToolListHidesToolsTheRoleCannotUse(t *testing.T) {
	ts := toolSet{schema: StaticSchemaSource{}, audit: &recordingAuditor{}, clock: time.Now}
	srv := newServer(ts, Caller{Role: "viewer"})
	st, ct := sdk.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if names := toolNames(t, cs); len(names) != 0 {
		t.Fatalf("a caller with no read capability must see no tools, saw %v", names)
	}
}

func TestToolCallAuditedAndActingModeRecorded(t *testing.T) {
	g := newFakeGateway(t, map[string]string{"proj1/u-admin": "admin", "proj1/u-editor": "editor"})
	aud := &recordingAuditor{}
	srv := testServer(t, testDeps(g, aud))

	call := func(sub, tool string, args map[string]any) *sdk.CallToolResult {
		res, err := connect(t, srv, testTenant, sub).CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("call %s: %v", tool, err)
		}
		return res
	}

	if res := call("u-admin", "list_models", nil); res.IsError {
		t.Fatalf("admin list_models failed: %+v", res.Content)
	}
	if res := call("u-editor", "describe_model", map[string]any{"name": "post"}); res.IsError {
		t.Fatalf("editor describe_model failed: %+v", res.Content)
	}
	if res := call("u-editor", "list_models", map[string]any{"elevated": true}); !res.IsError {
		t.Fatal("an editor asking to elevate must get a tool error")
	}
	if res := call("u-admin", "describe_model", map[string]any{"name": "missing"}); !res.IsError {
		t.Fatal("an unknown model must be a tool error, not a protocol error")
	}

	aud.mu.Lock()
	defer aud.mu.Unlock()
	want := []AuditEntry{
		{Sub: "u-admin", ClientID: "client-1", Tool: "list_models", ActingMode: "elevated", Result: ResultOK},
		{Sub: "u-editor", ClientID: "client-1", Tool: "describe_model", ActingMode: "studio", Result: ResultOK},
		{Sub: "u-editor", ClientID: "client-1", Tool: "list_models", ActingMode: "", Result: ResultDenied},
		{Sub: "u-admin", ClientID: "client-1", Tool: "describe_model", ActingMode: "elevated", Result: ResultError},
	}
	if len(aud.entries) != len(want) {
		t.Fatalf("audit entries = %d, want %d: %+v", len(aud.entries), len(want), aud.entries)
	}
	for i, w := range want {
		g := aud.entries[i]
		if g.Sub != w.Sub || g.ClientID != w.ClientID || g.Tool != w.Tool || g.ActingMode != w.ActingMode ||
			g.Result != w.Result || g.Tenant != testTenant {
			t.Fatalf("entry %d = %+v, want %+v", i, g, w)
		}
	}
}

func TestPanicInToolBodyIsAToolError(t *testing.T) {
	aud := &recordingAuditor{}
	ts := toolSet{audit: aud, clock: time.Now}
	c := Caller{Identity: Identity{Sub: "u"}, Role: "admin"}
	c.Perms, _ = permsFor("admin")
	h := guarded(ts, fixedCaller(c), "boom", OpRead,
		func(struct{}) *bool { return nil },
		func(context.Context, Caller, struct{}, string) (struct{}, error) { panic("x") })
	res, _, err := h(context.Background(), nil, struct{}{})
	if err != nil || res == nil || !res.IsError {
		t.Fatalf("res=%+v err=%v, want a tool error result", res, err)
	}
	if len(aud.entries) != 1 || aud.entries[0].Result != ResultError {
		t.Fatalf("audit = %+v", aud.entries)
	}
}
