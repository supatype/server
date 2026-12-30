package platformmcp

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
)

const (
	testResource = "https://mcp.example.test/mcp"
	testIssuer   = "https://api.example.test/auth/v1"
	testKey      = "platform-proof-key-for-tests"
	testSub      = "user-1"
)

// seen is one request the fake control plane got.
type seen struct {
	method, uri, auth, proof, cookie, body, contentType string
}

// fakeControlPlane answers /internal/mcp/account routes from a table and records every request.
type fakeControlPlane struct {
	mu     sync.Mutex
	seen   []seen
	status int
	body   string
	// subject is the verified subject the answer carries. Empty echoes the token's own sub, as a
	// control plane that verified the token would; noSubject leaves the header off.
	subject   string
	noSubject bool
	gate      chan struct{}
	srv       *httptest.Server
}

func newFakeControlPlane(t *testing.T) *fakeControlPlane {
	t.Helper()
	f := &fakeControlPlane{status: http.StatusOK, body: `{"data":[]}`}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeControlPlane) serve(w http.ResponseWriter, r *http.Request) {
	sent, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.seen = append(f.seen, seen{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("X-Supatype-MCP-Proof"), r.Header.Get("Cookie"), string(sent), r.Header.Get("Content-Type")})
	status, body, subject, gate, none := f.status, f.body, f.subject, f.gate, f.noSubject
	f.mu.Unlock()
	if subject == "" {
		subject = subOf(r.Header.Get("Authorization"))
	}
	if gate != nil {
		<-gate
	}
	if !none {
		w.Header().Set(SubjectHeader, subject)
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func subOf(authorization string) string {
	var c jwt.MapClaims
	_, _, _ = jwt.NewParser().ParseUnverified(strings.TrimPrefix(authorization, "Bearer "), &c)
	sub, _ := c["sub"].(string)
	return sub
}

func (f *fakeControlPlane) reply(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.body = status, body
}

func (f *fakeControlPlane) requests() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seen(nil), f.seen...)
}

func (f *fakeControlPlane) only(t *testing.T) seen {
	t.Helper()
	got := f.requests()
	if len(got) != 1 {
		t.Fatalf("control plane got %d requests, want 1: %v", len(got), got)
	}
	return got[0]
}

// recordingAuditor keeps the audit entries.
type recordingAuditor struct {
	mu      sync.Mutex
	entries []mcpserver.AuditEntry
}

func (a *recordingAuditor) Record(e mcpserver.AuditEntry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
}

func (a *recordingAuditor) all() []mcpserver.AuditEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]mcpserver.AuditEntry(nil), a.entries...)
}

// rig is the platform MCP behind an httptest server, with a fake control plane behind it.
type rig struct {
	cp    *fakeControlPlane
	audit *recordingAuditor
	srv   *httptest.Server
}

func newRig(t *testing.T, maxCalls int, set ...func(*Deps)) *rig {
	t.Helper()
	cp := newFakeControlPlane(t)
	aud := &recordingAuditor{}
	deps := Deps{
		Resource: testResource, Issuer: testIssuer, ControlPlaneURL: cp.srv.URL, ProofKey: testKey,
		Audit: aud, MaxCallsPerAccount: maxCalls,
	}
	for _, s := range set {
		s(&deps)
	}
	h, err := Handler(deps)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &rig{cp: cp, audit: aud, srv: srv}
}

func claims() jwt.MapClaims {
	return jwt.MapClaims{
		"sub": testSub, "aud": []string{testResource}, "iss": testIssuer, "client_id": "client-1",
		"scope": "mcp:read org:o1", "exp": time.Now().Add(time.Hour).Unix(),
	}
}

// mint signs claims with a key the MCP does not hold: it must never need it.
func mint(t *testing.T, c jwt.MapClaims) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString([]byte("not-the-mcp-secret-32-bytes-long!"))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func with(c jwt.MapClaims, k string, v any) jwt.MapClaims {
	out := jwt.MapClaims{}
	for key, val := range c {
		out[key] = val
	}
	if v == nil {
		delete(out, k)
	} else {
		out[k] = v
	}
	return out
}

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// connect opens an MCP client session as the holder of token.
func (r *rig) connect(t *testing.T, token string) *sdk.ClientSession {
	t.Helper()
	tr := &sdk.StreamableClientTransport{Endpoint: r.srv.URL + mcpserver.MCPPath, HTTPClient: &http.Client{Transport: bearerTransport{token}}, DisableStandaloneSSE: true}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(context.Background(), tr, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func callTool(t *testing.T, cs *sdk.ClientSession, tool string, args map[string]any) *sdk.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", tool, err)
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

func structured(t *testing.T, res *sdk.CallToolResult) map[string]json.RawMessage {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool failed: %s", textOf(res))
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// post sends one raw JSON-RPC request to /mcp.
func (r *rig) post(t *testing.T, header http.Header, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+mcpserver.MCPPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

const listOrgsCall = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_organizations","arguments":{}}}`
