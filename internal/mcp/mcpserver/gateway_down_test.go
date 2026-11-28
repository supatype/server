package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// refusedGateway is the address of a gateway with nothing listening, which is
// what a paused Cloud project's Service answers with.
func refusedGateway(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	return url
}

func doRefused(t *testing.T, up HTTPUpstream) error {
	t.Helper()
	_, err := up.Do(context.Background(), UpstreamRequest{Gateway: refusedGateway(t), TenantHeaders: kongHeaders(testTenant), Method: http.MethodGet, Path: "/x"})
	if err == nil {
		t.Fatal("a refused connection must fail")
	}
	return err
}

func TestRefusedGatewayIsPausedWhenTheControlPlaneSaysSo(t *testing.T) {
	cp := newStatusServer(t, http.StatusOK, `{"status":"paused","pauseReason":"manual"}`)
	err := doRefused(t, HTTPUpstream{Paused: cp.checker()})
	if !errors.Is(err, ErrProjectPaused) {
		t.Fatalf("err = %v, want ErrProjectPaused", err)
	}
	if got := cp.paths(); len(got) != 1 || got[0] != "/internal/mcp/projects/proj1/status" || cp.lastAuth != "Bearer cp-token" {
		t.Fatalf("status calls = %v, auth = %q", got, cp.lastAuth)
	}
}

func TestRefusedGatewayOfAnActiveProjectIsUnreachable(t *testing.T) {
	cp := newStatusServer(t, http.StatusOK, `{"status":"active"}`)
	err := doRefused(t, HTTPUpstream{Paused: cp.checker()})
	if errors.Is(err, ErrProjectPaused) || !errors.Is(err, ErrGatewayUnreachable) {
		t.Fatalf("err = %v, want ErrGatewayUnreachable and not paused", err)
	}
}

func TestRefusedGatewayWithAFailingStatusCheckIsUnreachable(t *testing.T) {
	for name, cp := range map[string]*statusServer{
		"500":       newStatusServer(t, http.StatusInternalServerError, `{"status":"paused"}`),
		"404":       newStatusServer(t, http.StatusNotFound, `{"status":"paused"}`),
		"not json":  newStatusServer(t, http.StatusOK, `<html>`),
		"401":       newStatusServer(t, http.StatusUnauthorized, `{"status":"paused"}`),
		"unreached": newStatusServer(t, http.StatusOK, `{"status":"paused"}`).closed(),
	} {
		err := doRefused(t, HTTPUpstream{Paused: cp.checker()})
		if errors.Is(err, ErrProjectPaused) || !errors.Is(err, ErrGatewayUnreachable) {
			t.Fatalf("%s: err = %v, want ErrGatewayUnreachable and not paused", name, err)
		}
	}
}

func TestStatusAnswerIsKeptBrieflyPerProject(t *testing.T) {
	cp := newStatusServer(t, http.StatusOK, `{"status":"paused"}`)
	now := time.Now()
	c := cp.checker()
	c.Clock = func() time.Time { return now }
	for i := 0; i < 5; i++ {
		if !c.IsPaused(context.Background(), testTenant) {
			t.Fatal("want paused")
		}
	}
	if len(cp.paths()) != 1 {
		t.Fatalf("a burst made %d status calls, want 1", len(cp.paths()))
	}
	c.IsPaused(context.Background(), otherTenant)
	now = now.Add(DefaultStatusTTL + time.Second)
	c.IsPaused(context.Background(), testTenant)
	if len(cp.paths()) != 3 {
		t.Fatalf("status calls = %v, want one per project plus one after the answer expired", cp.paths())
	}
}

func TestRefusedGatewayIsNeverPausedOnSelfHost(t *testing.T) {
	cp := newStatusServer(t, http.StatusOK, `{"status":"paused"}`)
	err := doRefused(t, HTTPUpstream{})
	if len(cp.paths()) != 0 || errors.Is(err, ErrProjectPaused) || !errors.Is(err, ErrGatewayUnreachable) {
		t.Fatalf("err = %v, want ErrGatewayUnreachable and not paused", err)
	}
}

func TestSlowGatewayIsNotPausedEvenInCloud(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	cp := newStatusServer(t, http.StatusOK, `{"status":"paused"}`)
	up := HTTPUpstream{Paused: cp.checker(), Timeout: 50 * time.Millisecond}
	_, err := up.Do(context.Background(), UpstreamRequest{Gateway: srv.URL, TenantHeaders: kongHeaders(testTenant), Method: http.MethodGet, Path: "/x"})
	if len(cp.paths()) != 0 || errors.Is(err, ErrProjectPaused) || !errors.Is(err, ErrGatewayUnreachable) {
		t.Fatalf("err = %v, want ErrGatewayUnreachable and not paused", err)
	}
}

// refusedServer is the MCP endpoint in front of a gateway that refuses connections.
func refusedServer(t *testing.T, paused PausedChecker) *httptest.Server {
	t.Helper()
	d := testDeps(newFakeGateway(t, nil), &recordingAuditor{})
	d.Tenancy = HeaderTenancy{OriginTemplate: originTemplate, GatewayTemplate: refusedGateway(t) + "/{tenant}"}
	d.Verifier = GatewayVerifier{Upstream: HTTPUpstream{Timeout: 2 * time.Second, Paused: paused}}
	return testServer(t, d)
}

func TestVerifyOfPausedProjectAnswers503WithTheMessage(t *testing.T) {
	srv := refusedServer(t, newStatusServer(t, http.StatusOK, `{"status":"paused"}`).checker())
	resp := post(t, srv.URL+MCPPath, "Bearer "+mintFor(t, testTenant, "u1"), kongHeaders(testTenant))
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	if !strings.Contains(body, `"error":"project_paused"`) || !strings.Contains(body, "Resume it from the Supatype dashboard") {
		t.Fatalf("body = %s", body)
	}
}

func TestVerifyOfUnreachableSelfHostGatewayDoesNotSayPaused(t *testing.T) {
	srv := refusedServer(t, nil)
	resp := post(t, srv.URL+MCPPath, "Bearer "+mintFor(t, testTenant, "u1"), kongHeaders(testTenant))
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	if !strings.Contains(body, `"error":"gateway_unreachable"`) || strings.Contains(strings.ToLower(body), "paused") {
		t.Fatalf("body = %s", body)
	}
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 512)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			return sb.String()
		}
	}
}

// toolCall is one tool run against a refused gateway, with the schema source that
// tool reads from.
type toolCall struct {
	tool   string
	args   map[string]any
	schema func(Upstream) SchemaSource
}

// refusedToolCalls are the two ways a tool reaches the gateway: list_models reads
// the schema from it, and list_records sends the data call to it.
var refusedToolCalls = []toolCall{
	{"list_models", map[string]any{}, func(up Upstream) SchemaSource { return GatewaySchemaSource{Upstream: up} }},
	{"list_records", map[string]any{"model": "post"}, func(Upstream) SchemaSource { return dataModels() }},
}

// callThroughRefusedGateway runs each tool for a caller whose gateway refuses
// connections, and returns what the agent reads from each.
func callThroughRefusedGateway(t *testing.T, paused PausedChecker) []string {
	t.Helper()
	up := HTTPUpstream{Paused: paused}
	perms, _ := permsFor("admin")
	id := Identity{Project: Project{Tenant: testTenant, Origin: "https://x.test", Gateway: refusedGateway(t)}, Sub: "u1", Token: testToken, TenantHeaders: kongHeaders(testTenant)}
	var texts []string
	for _, tc := range refusedToolCalls {
		ts := toolSet{schema: tc.schema(up), audit: &recordingAuditor{}, clock: time.Now, upstream: up}
		texts = append(texts, runTool(t, newServer(ts, Caller{Identity: id, Role: "admin", Perms: perms}), tc))
	}
	return texts
}

// runTool calls a tool on the server and returns its tool-error text.
func runTool(t *testing.T, srv *sdk.Server, tc toolCall) string {
	t.Helper()
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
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
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: tc.tool, Arguments: tc.args})
	if err != nil {
		t.Fatalf("%s: %v", tc.tool, err)
	}
	if !res.IsError {
		t.Fatalf("%s must be a tool error", tc.tool)
	}
	return textOf(res)
}

func TestToolCallsOnPausedProjectReturnTheMessage(t *testing.T) {
	for _, text := range callThroughRefusedGateway(t, newStatusServer(t, http.StatusOK, `{"status":"paused"}`).checker()) {
		if text != ErrProjectPaused.Error() {
			t.Fatalf("tool error = %q, want %q", text, ErrProjectPaused.Error())
		}
	}
}

func TestToolCallsOnUnreachableSelfHostGatewayDoNotSayPaused(t *testing.T) {
	for _, text := range callThroughRefusedGateway(t, nil) {
		if text != ErrGatewayUnreachable.Error() {
			t.Fatalf("tool error = %q, want %q", text, ErrGatewayUnreachable.Error())
		}
	}
}

// statusServer stands in for the control plane's status route.
type statusServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	calls    []string
	lastAuth string
}

func newStatusServer(t *testing.T, status int, body string) *statusServer {
	t.Helper()
	s := &statusServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.calls = append(s.calls, r.URL.Path)
		s.lastAuth = r.Header.Get("Authorization")
		s.mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *statusServer) closed() *statusServer {
	s.srv.Close()
	return s
}

func (s *statusServer) checker() *ControlPlaneStatus {
	return &ControlPlaneStatus{URLTemplate: s.srv.URL + "/internal/mcp/projects/{tenant}/status", Token: "cp-token"}
}

func (s *statusServer) paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}
