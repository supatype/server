package appmcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
)

const testTenant mcpserver.Tenant = "proj1"

const (
	testOrigin = "https://proj1.example.test"
	gatewayKey = "gateway-key-of-proj1"
	goodAPIKey = "stmcp_0123456789abcdefghijABCDEFGHIJ0123456789"
)

// testManifest is what the gateway answers on /app-mcp/models: Task with every operation but
// publish, Note read only, Page versioned and publishable.
const testManifest = `{
  "name": "Acme Tasks",
  "instructions": "Manage the signed-in user tasks.",
  "models": [
    {"model": "Task", "schema": "public", "table": "task", "description": "A to-do item that belongs to the signed-in user",
     "tool_prefix": "task", "operations": ["read", "create", "update", "delete"], "key": ["id"], "confirm_delete": true, "versions": false,
     "fields": [
       {"name": "id", "type": "uuid", "readable": true, "writable": false, "required": false, "enum": null, "description": null},
       {"name": "title", "type": "text", "readable": true, "writable": true, "required": true, "enum": null, "description": "What needs doing"},
       {"name": "status", "type": "text", "readable": true, "writable": true, "required": false, "enum": ["open", "done", "archived"], "description": "open, done or archived"},
       {"name": "points", "type": "int4", "readable": true, "writable": true, "required": false, "enum": null, "description": null}
     ]},
    {"model": "Note", "schema": "public", "table": "note", "description": "A private note",
     "tool_prefix": "", "operations": ["read"], "key": ["id"], "confirm_delete": true, "versions": false,
     "fields": [
       {"name": "id", "type": "uuid", "readable": true, "writable": false, "required": false, "enum": null, "description": null},
       {"name": "body", "type": "text", "readable": true, "writable": true, "required": false, "enum": null, "description": null}
     ]},
    {"model": "Page", "schema": "public", "table": "page", "description": "A published page",
     "tool_prefix": "page", "operations": ["read", "publish", "delete"], "key": ["id"], "confirm_delete": false, "versions": true,
     "fields": [
       {"name": "id", "type": "uuid", "readable": true, "writable": false, "required": false, "enum": null, "description": null},
       {"name": "title", "type": "text", "readable": true, "writable": true, "required": true, "enum": null, "description": null}
     ]}
  ]}`

// gwRequest is one request the fake gateway saw.
type gwRequest struct {
	Method, URI, Auth, Body string
	Header                  http.Header
	Proved                  bool
}

// fakeGateway stands in for the project's gateway, with the app MCP routes of the contract.
type fakeGateway struct {
	srv *httptest.Server

	mu   sync.Mutex
	reqs []gwRequest

	manifest     string
	verifyStatus int
	verifyBody   string
	keyStatus    int
	keyToken     string
	// origins is the body of /app-mcp/origins and originsStatus its status.
	origins       string
	originsStatus int
	restStatus    int
	restBody      string
	restHeader    http.Header
	// bulkStatus and bulkBody answer the gateway's bulk route.
	bulkStatus int
	bulkBody   string
	// nestedStatus and nestedBody answer the gateway's nested write route.
	nestedStatus int
	nestedBody   string
	// blockToken, when set, holds every data call made with that bearer until restDelay is closed.
	blockToken  string
	restDelay   chan struct{}
	restEntered chan struct{}
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	g := &fakeGateway{
		manifest: testManifest, verifyStatus: 200, keyStatus: 200, restStatus: 200, restBody: `[]`, bulkStatus: 200, bulkBody: `{"results":[]}`, nestedStatus: 200, nestedBody: `{}`, origins: `{"origins":[]}`, originsStatus: 200,
		verifyBody: `{"sub":"u1","email":"u1@example.test","client_id":"client-1","scopes":["mcp:read","mcp:write"]}`,
	}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	proof := mcpproof.Verify(gatewayKey, r.Header.Get(mcpproof.Header),
		mcpproof.Call{Method: r.Method, Target: r.URL.RequestURI(), Tenant: r.Header.Get(modes.TenantHeader), Token: token, Body: body}, time.Now())
	g.mu.Lock()
	g.reqs = append(g.reqs, gwRequest{Method: r.Method, URI: r.URL.RequestURI(), Auth: token, Body: string(body), Header: r.Header.Clone(), Proved: proof})
	g.mu.Unlock()
	if !proof {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch {
	case r.URL.Path == "/app-mcp/auth/verify":
		g.answer(w, g.verifyStatus, g.verifyBody, nil)
	case r.URL.Path == "/app-mcp/models":
		g.answer(w, g.verifyStatus, g.manifest, nil)
	case r.URL.Path == "/app-mcp/origins":
		g.answer(w, g.originsStatus, g.origins, nil)
	case r.URL.Path == "/app-mcp/auth/key":
		g.answer(w, g.keyStatus, `{"access_token":"`+g.keyToken+`","expires_in":300}`, nil)
	case strings.HasPrefix(r.URL.Path, "/rest/v1/"), strings.HasPrefix(r.URL.Path, "/app-mcp/tools/"):
		g.rest(w, token)
	case strings.HasPrefix(r.URL.Path, "/app-mcp/bulk/"):
		g.answer(w, g.bulkStatus, g.bulkBody, nil)
	case strings.HasPrefix(r.URL.Path, "/app-mcp/nested/"):
		g.answer(w, g.nestedStatus, g.nestedBody, nil)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *fakeGateway) rest(w http.ResponseWriter, token string) {
	if g.blockToken != "" && token == g.blockToken {
		g.restEntered <- struct{}{}
		select {
		case <-g.restDelay:
		case <-time.After(3 * time.Second): // a test that forgot to release must fail, not hang
		}
	}
	g.answer(w, g.restStatus, g.restBody, g.restHeader)
}

func (g *fakeGateway) answer(w http.ResponseWriter, status int, body string, h http.Header) {
	for k, vs := range h {
		w.Header()[k] = vs
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// seen returns the requests whose target starts with prefix.
func (g *fakeGateway) seen(prefix string) []gwRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []gwRequest
	for _, r := range g.reqs {
		if strings.HasPrefix(r.URI, prefix) {
			out = append(out, r)
		}
	}
	return out
}

func (g *fakeGateway) total() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.reqs)
}

type recordingAuditor struct {
	mu      sync.Mutex
	entries []mcpserver.AuditEntry
}

func (r *recordingAuditor) Record(e mcpserver.AuditEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, e)
}

func (r *recordingAuditor) all() []mcpserver.AuditEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]mcpserver.AuditEntry(nil), r.entries...)
}

type recordingUsage struct {
	mu     sync.Mutex
	counts map[mcpserver.Surface]int
}

func (u *recordingUsage) CountSurface(_ mcpserver.Tenant, s mcpserver.Surface) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.counts == nil {
		u.counts = map[mcpserver.Surface]int{}
	}
	u.counts[s]++
}

func (u *recordingUsage) get(s mcpserver.Surface) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.counts[s]
}

// rig is the app MCP in front of the fake gateway.
type rig struct {
	gw  *fakeGateway
	srv *httptest.Server
	// handler is what srv serves, for a request that must not go through a client.
	handler http.Handler
	audit   *recordingAuditor
	usage   *recordingUsage
	// kong are the tenant headers every client request carries.
	kong http.Header
}

func newRig(t *testing.T, mutate func(*Deps)) *rig {
	t.Helper()
	g := newFakeGateway(t)
	r := &rig{gw: g, audit: &recordingAuditor{}, usage: &recordingUsage{}}
	up := mcpserver.HTTPUpstream{Timeout: 5 * time.Second, Keys: mcpserver.FixedGatewayKey(gatewayKey)}
	d := Deps{
		Tenancy: mcpserver.FixedTenancy{Tenant: testTenant, Origin: testOrigin, Gateway: g.srv.URL},
		Verify:  up, Data: up, Audit: r.audit, Usage: r.usage, Limits: DefaultLimits(), Keys: mcpserver.FixedGatewayKey(gatewayKey),
	}
	if mutate != nil {
		mutate(&d)
	}
	h, err := Handler(d)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	// The origin comes from the Host the client used, so the rig presents the project's host whatever
	// loopback address the test server listens on, as the gateway in front of the MCP does.
	// The SDK's DNS rebinding guard rejects a non-localhost Host on a loopback listener, which only the
	// test server is, so the rig hides its local address from it as a real, non-loopback listener would.
	r.handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		req.Host = strings.TrimPrefix(testOrigin, "https://")
		h.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, nil)))
	})
	r.srv = httptest.NewServer(r.handler)
	t.Cleanup(r.srv.Close)
	return r
}

// token is an app MCP access token for sub: the audience is the app resource. The MCP does not
// check the signature, which is the gateway's job.
func token(t *testing.T, sub string, mutate func(jwt.MapClaims)) string {
	t.Helper()
	claims := jwt.MapClaims{
		"sub": sub, "aud": []string{testOrigin + "/mcp/v1"}, "iss": testOrigin + "/auth/v1", "client_id": "client-1",
		"scope": "mcp:read mcp:write", "exp": time.Now().Add(10 * time.Minute).Unix(), "iat": time.Now().Unix(),
	}
	if mutate != nil {
		mutate(claims)
	}
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("any-secret-of-at-least-32-bytes!!"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// bearer adds a fixed Authorization header to every request.
type bearer struct {
	token string
	// headers are set on every request too, as Kong would.
	headers http.Header
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	for k, vs := range b.headers {
		r.Header[k] = vs
	}
	return http.DefaultTransport.RoundTrip(r)
}

// connect opens an MCP client session against the rig, signed in with tok.
func (r *rig) connect(t *testing.T, tok string) *sdk.ClientSession {
	t.Helper()
	cs, err := r.connectErr(tok)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func (r *rig) connectErr(tok string) (*sdk.ClientSession, error) {
	tr := &sdk.StreamableClientTransport{
		Endpoint: r.srv.URL + "/mcp/v1", HTTPClient: &http.Client{Transport: bearer{token: tok, headers: r.kong}},
		DisableStandaloneSSE: true, MaxRetries: -1,
	}
	return sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(context.Background(), tr, nil)
}

func toolNames(t *testing.T, cs *sdk.ClientSession) map[string]*sdk.Tool {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	out := map[string]*sdk.Tool{}
	for _, tool := range res.Tools {
		out[tool.Name] = tool
	}
	return out
}

func call(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any) *sdk.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return res
}

func textOf(res *sdk.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// structured is a tool's structured output as a map of raw JSON.
func structured(t *testing.T, res *sdk.CallToolResult) map[string]json.RawMessage {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool failed: %s", textOf(res))
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("structured %s: %v", raw, err)
	}
	return out
}

// schemaOf reads a tool's input schema as a generic map.
func schemaOf(t *testing.T, tool *sdk.Tool) map[string]any {
	t.Helper()
	raw, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}
