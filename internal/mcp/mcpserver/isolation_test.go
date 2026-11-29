package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/modes"
)

// Isolation between projects at the MCP layer (design list items 2, 3, 6, 7).
// The fake gateway verifies like a managed one: each tenant's token with that
// tenant's own secret, and the Kong signature with that tenant's own key.

const listRecordsCall = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_records","arguments":{"model":"post"}}}`

// isolationRig is a header-tenancy service over the fake gateway with every
// project-specific side effect recorded.
type isolationRig struct {
	g      *fakeGateway
	srv    *httptest.Server
	schema *recordingSchema
	up     *fakeUpstream
	usage  *recordingUsage
	audit  *recordingAuditor
	deps   Deps
}

func newIsolationRig(t *testing.T, members map[string]string, maxCalls int, up *fakeUpstream) *isolationRig {
	t.Helper()
	r := &isolationRig{
		g: newFakeGateway(t, members), schema: &recordingSchema{StaticSchemaSource: testModels()},
		up: up, usage: &recordingUsage{}, audit: &recordingAuditor{},
	}
	r.deps = Deps{
		Tenancy: r.g.tenancy(), Verifier: GatewayVerifier{Upstream: HTTPUpstream{Timeout: 2 * time.Second}},
		Schema: r.schema, Upstream: up, Audit: r.audit, Usage: r.usage, MaxConcurrentCalls: maxCalls,
	}
	r.srv = testServer(t, r.deps)
	return r
}

// nothingDone fails the test if anything was done for any project beyond
// asking its gateway to verify.
func (r *isolationRig) nothingDone(t *testing.T) {
	t.Helper()
	if n := r.schema.count(); n != 0 {
		t.Errorf("schema read %d times", n)
	}
	if n := r.up.count(); n != 0 {
		t.Errorf("upstream data calls = %d", n)
	}
	if got := r.usage.snapshot(); len(got) != 0 {
		t.Errorf("metered = %v", got)
	}
	// The audit line is written by the same wrapper that takes the slot, so
	// no audit line means no slot was taken either.
	if n := r.audit.count(); n != 0 {
		t.Errorf("audit entries = %d: a tool handler ran", n)
	}
	for _, tenant := range []Tenant{testTenant, otherTenant} {
		for _, path := range r.g.callsTo(tenant) {
			if path != verifyPath {
				t.Errorf("%s gateway was called on %s before verification succeeded", tenant, path)
			}
		}
	}
}

func (r *isolationRig) post(t *testing.T, token string, h http.Header) int {
	t.Helper()
	return postBody(t, r.srv.URL+MCPPath, "Bearer "+token, h, listRecordsCall).StatusCode
}

func listPosts() *sdk.CallToolParams {
	return &sdk.CallToolParams{Name: "list_records", Arguments: map[string]any{"model": "post"}}
}

// resultText is a call's text, or empty when there is no result.
func resultText(res *sdk.CallToolResult) string {
	if res == nil {
		return ""
	}
	return textOf(res)
}

// Item 2: a token for A is refused on B, whichever way it is dressed up.
func TestTokenForOneProjectIsRefusedOnAnother(t *testing.T) {
	r := newIsolationRig(t, map[string]string{"proj1/u1": "admin", "proj2/u1": "admin"}, 0, &fakeUpstream{})
	// A's own token, sent to B through Kong: B's resource is not its audience.
	if s := r.post(t, mintFor(t, testTenant, "u1"), kongHeaders(otherTenant)); s != http.StatusUnauthorized {
		t.Errorf("A's token on B: status %d, want 401", s)
	}
	if calls := r.g.callCount(); calls != 0 {
		t.Errorf("A's token on B reached a gateway %d times; its audience alone refuses it", calls)
	}
	// Signed with A's secret but claiming B's audience and issuer: only B's
	// gateway can tell, and it does.
	forged := sign(t, testTenant, claimsFor(otherTenant, "u1"))
	if s := r.post(t, forged, kongHeaders(otherTenant)); s != http.StatusUnauthorized {
		t.Errorf("A-signed token claiming B: status %d, want 401", s)
	}
	if got := r.g.callsTo(otherTenant); len(got) != 1 || got[0] != verifyPath {
		t.Errorf("B's gateway calls = %v, want one verify", got)
	}
	if got := r.g.callsTo(testTenant); len(got) != 0 {
		t.Errorf("A's gateway calls = %v, want none", got)
	}
	r.nothingDone(t)
}

func withClaim(c jwt.MapClaims, k string, v any) jwt.MapClaims {
	c[k] = v
	return c
}

// Item 2: tokens that were not issued for B's MCP resource are refused on B,
// even when B's own secret signed them.
func TestTokensNotIssuedForTheMCPResourceAreRefused(t *testing.T) {
	r := newIsolationRig(t, map[string]string{"proj2/u1": "admin"}, 0, &fakeUpstream{})
	cases := map[string]jwt.MapClaims{
		"audience is A's resource": withClaim(claimsFor(otherTenant, "u1"), "aud", projectOf(testTenant).Resource()),
		"plain app token":          withClaim(claimsFor(otherTenant, "u1"), "aud", "authenticated"),
		"audience list without the resource": withClaim(claimsFor(otherTenant, "u1"), "aud",
			[]string{"authenticated", projectOf(otherTenant).Origin}),
		"Cloud studio token": {
			"sub": "u1", "role": "authenticated", "aud": "authenticated", "studio": true, "iss": "supatype",
			"exp": time.Now().Add(time.Hour).Unix(),
		},
	}
	for name, claims := range cases {
		if s := r.post(t, sign(t, otherTenant, claims), kongHeaders(otherTenant)); s != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, s)
		}
	}
	if calls := r.g.callCount(); calls != 0 {
		t.Errorf("tokens for another audience reached the gateway %d times", calls)
	}
	r.nothingDone(t)
}

// Item 3: a forged or missing tenant header gets nothing done for any project
// before it is refused: no schema read, data call, meter, slot or audit.
func TestForgedTenantHeaderDoesNothingForTheProject(t *testing.T) {
	r := newIsolationRig(t, map[string]string{"proj1/u1": "admin", "proj2/u1": "admin"}, 1, &fakeUpstream{})
	tok := mintFor(t, testTenant, "u1")
	forged := map[string]http.Header{
		"no signature":      {modes.TenantHeader: {string(testTenant)}},
		"signature for B":   {modes.TenantHeader: {string(testTenant)}, modes.TenantSigHeader: {kongSig(otherTenant)}},
		"garbage signature": {modes.TenantHeader: {string(testTenant)}, modes.TenantSigHeader: {"00"}},
	}
	for name, h := range forged {
		if s := r.post(t, tok, h); s != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, s)
		}
	}
	if s := r.post(t, tok, http.Header{}); s != http.StatusBadRequest {
		t.Errorf("no tenant: status %d, want 400", s)
	}
	r.nothingDone(t)

	// The same rig records a verified call, so the silence above is real.
	res, err := connect(t, r.srv, testTenant, "u1").CallTool(context.Background(), listPosts())
	if err != nil || res.IsError {
		t.Fatalf("verified call: %v %s", err, resultText(res))
	}
	if r.schema.count() == 0 || r.up.count() == 0 || r.usage.snapshot()[testTenant] != 1 || r.audit.count() != 1 {
		t.Fatalf("a verified call must be recorded: schema %d upstream %d usage %v audit %d",
			r.schema.count(), r.up.count(), r.usage.snapshot(), r.audit.count())
	}
}

// hostTransport sends every request with the headers given and a Host of
// another project.
type hostTransport struct {
	headers http.Header
	host    string
}

func (h hostTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, vs := range h.headers {
		r.Header[k] = vs
	}
	r.Host = h.host
	return http.DefaultTransport.RoundTrip(r)
}

// Item 6: data calls go to the verified project's gateway, whatever Host or
// forwarding headers the request carries.
func TestUpstreamURLNeverComesFromHost(t *testing.T) {
	r := newIsolationRig(t, map[string]string{"proj1/u1": "admin"}, 0, &fakeUpstream{})
	h := kongHeaders(testTenant)
	h.Set("Authorization", "Bearer "+mintFor(t, testTenant, "u1"))
	h.Set("X-Forwarded-Host", "proj2.example.test")
	h.Set("Forwarded", "host=proj2.example.test")
	cs := connectWithClient(t, offLoopbackServer(t, r.deps), &http.Client{Transport: hostTransport{headers: h, host: "proj2.example.test"}})
	if res, err := cs.CallTool(context.Background(), listPosts()); err != nil || res.IsError {
		t.Fatalf("call: %v %s", err, resultText(res))
	}
	want := r.g.srv.URL + "/proj1"
	r.up.mu.Lock()
	defer r.up.mu.Unlock()
	if len(r.up.requests) == 0 {
		t.Fatal("no data call was made")
	}
	for _, req := range r.up.requests {
		if req.Gateway != want {
			t.Errorf("data call went to %q, want %q", req.Gateway, want)
		}
	}
	if got := r.g.callsTo(otherTenant); len(got) != 0 {
		t.Errorf("the Host header steered calls %v to another project's gateway", got)
	}
}

// Item 7: the cap on calls in flight and the meter are per verified project.
// The same user is a member of both, so only the project tells them apart.
func TestConcurrencyAndMeterAreKeyedByVerifiedProject(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	up := &fakeUpstream{}
	r := newIsolationRig(t, map[string]string{"proj1/u1": "admin", "proj2/u1": "admin"}, 1, up)
	up.hook = func(req UpstreamRequest) {
		if req.Gateway == r.g.srv.URL+"/proj1" {
			entered <- struct{}{}
			<-release
		}
	}

	a := connect(t, r.srv, testTenant, "u1")
	b := connect(t, r.srv, otherTenant, "u1")
	done := make(chan struct{})
	go func() { defer close(done); _, _ = a.CallTool(context.Background(), listPosts()) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("A's first call never reached its gateway")
	}
	if res, err := a.CallTool(context.Background(), listPosts()); err != nil || !res.IsError || resultText(res) != busyMessage {
		t.Errorf("A's second call: %v %q, want throttled", err, resultText(res))
	}
	if res, err := b.CallTool(context.Background(), listPosts()); err != nil || res.IsError {
		t.Errorf("B must not share A's cap: %v %s", err, resultText(res))
	}
	close(release)
	<-done
	if got := r.usage.snapshot(); got[testTenant] != 2 || got[otherTenant] != 1 || len(got) != 2 {
		t.Errorf("metered = %v, want proj1:2 proj2:1", got)
	}
}

// offLoopbackServer serves the handler as a pod does, where requests do not
// arrive on a loopback address. On loopback the SDK refuses any Host that is
// not localhost (DNS rebinding protection), which would hide what this test
// checks: a request whose Host names another project.
func offLoopbackServer(t *testing.T, d Deps) *httptest.Server {
	t.Helper()
	h, err := Handler(d)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, nil)))
	}))
	t.Cleanup(srv.Close)
	return srv
}
