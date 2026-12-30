package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/mcp/appmcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

// These run the real app MCP in front of the real gateway, over HTTP, with only PostgREST and the
// functions worker faked. They hold the behaviour a person sees, whichever side a cap sits on.

// slowUpstream is a PostgREST or functions worker that counts what it runs at once, by caller, and
// answers each call after delay, or when release is called for a caller named in held. Like PostgREST it
// goes on with a call whose client has gone.
type slowUpstream struct {
	srv     *httptest.Server
	delay   time.Duration
	hold    chan struct{}
	release func()

	mu            sync.Mutex
	held          map[string]bool
	running, peak int
	started       map[string]int
}

func newSlowUpstream(t *testing.T, delay time.Duration) *slowUpstream {
	t.Helper()
	s := &slowUpstream{delay: delay, hold: make(chan struct{}), held: map[string]bool{}, started: map[string]int{}}
	s.release = sync.OnceFunc(func() { close(s.hold) })
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(func() { s.release(); s.srv.Close() })
	return s
}

func (s *slowUpstream) serve(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	claims := jwt.MapClaims{}
	_, _, _ = jwt.NewParser().ParseUnverified(bearerToken(r), claims)
	sub, _ := claims["sub"].(string)
	s.mu.Lock()
	s.started[sub]++
	s.running++
	s.peak = max(s.peak, s.running)
	held := s.held[sub]
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.running--; s.mu.Unlock() }()
	if held {
		<-s.hold
	}
	time.Sleep(s.delay)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`[{"id":"1","title":"a"}]`))
}

// count is how many calls of sub reached the upstream, and highest the most it ran at once.
func (s *slowUpstream) count(sub string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started[sub]
}

func (s *slowUpstream) highest() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peak
}

// lineStack is one gateway with a number of app MCP replicas in front of it.
type lineStack struct {
	rest, functions *slowUpstream
	gateway         *httptest.Server
	replicas        []*httptest.Server
	mcp             *appMCP
}

func newLineStack(t *testing.T, replicas int, delay time.Duration, opts ...rigOption) *lineStack {
	t.Helper()
	return newLineStackOf(t, toolManifest(), replicas, delay, opts...)
}

func newLineStackOf(t *testing.T, m *proxy.RouteManifest, replicas int, delay time.Duration, opts ...rigOption) *lineStack {
	t.Helper()
	s := &lineStack{rest: newSlowUpstream(t, delay), functions: newSlowUpstream(t, delay)}
	a := &appRig{sessions: &fakeSessions{}, keys: &fakeKeys{}}
	all := append([]rigOption{withMCPKey, func(c *config.Config) {
		c.PostgRESTURL, c.FunctionsWorkerURL = s.rest.srv.URL, s.functions.srv.URL
	}}, opts...)
	var deps *Deps
	a.rig = newRigWith(t, "dev", m,
		[]DepsOption{func(d *Deps) { deps = d }, WithAppMCP(a.keys, appIssuer), WithSessionCheck(a.sessions.check), WithTxWrite(txwrite.New(txwrite.Config{}))}, all...)
	s.mcp = deps.AppMCP
	s.gateway = httptest.NewServer(a.handler)
	t.Cleanup(s.gateway.Close)
	for range replicas {
		s.replicas = append(s.replicas, newMCPReplica(t, s.gateway.URL))
	}
	return s
}

func newMCPReplica(t *testing.T, gateway string) *httptest.Server {
	t.Helper()
	up := mcpserver.HTTPUpstream{Keys: mcpserver.FixedGatewayKey(testMCPKey)}
	h, err := appmcp.Handler(appmcp.Deps{
		Tenancy: mcpserver.FixedTenancy{Tenant: testTenant, Origin: appOrigin, Gateway: gateway},
		Verify:  up, Data: up, Audit: discardAudit{}, Limits: appmcp.DefaultLimits(), LineWait: proxy.AppMCPLineWait,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The SDK's rebinding guard refuses a foreign Host on a loopback listener, which only a test server is.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		req.Host = strings.TrimPrefix(appOrigin, "https://")
		h.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, nil)))
	}))
	t.Cleanup(srv.Close)
	return srv
}

type discardAudit struct{}

func (discardAudit) Record(mcpserver.AuditEntry) {}

// asBearer signs every request of one client in as a user.
type asBearer string

func (b asBearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

// client is an agent signed in as sub on one replica.
func (s *lineStack) client(t *testing.T, replica int, sub string) *sdk.ClientSession {
	t.Helper()
	tr := &sdk.StreamableClientTransport{
		Endpoint:             s.replicas[replica].URL + "/mcp/v1",
		HTTPClient:           &http.Client{Transport: asBearer(signApp(t, appClaims(withClaim("sub", sub))))},
		DisableStandaloneSSE: true, MaxRetries: -1,
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(context.Background(), tr, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// burst sends n calls of a tool at once and returns a function that waits for them and gives back the
// text of each one that failed.
func burst(cs *sdk.ClientSession, tool string, n int) (failed func() []string) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var bad []string
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if msg := callOnce(context.Background(), cs, tool); msg != "" {
				mu.Lock()
				bad = append(bad, msg)
				mu.Unlock()
			}
		}()
	}
	return func() []string { wg.Wait(); return bad }
}

// callOnce makes one call and returns why it failed, or nothing.
func callOnce(ctx context.Context, cs *sdk.ClientSession, tool string) string {
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: map[string]any{}})
	if err != nil {
		return "transport: " + err.Error()
	}
	if !res.IsError {
		return ""
	}
	for _, c := range res.Content {
		if text, ok := c.(*sdk.TextContent); ok {
			return text.Text
		}
	}
	return "an error with no text"
}

// eventually fails the test when ok does not become true soon.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

func TestE2EABurstOfQuickCallsFromOneUserIsServedInFull(t *testing.T) {
	for _, n := range []int{6, 10, 30} {
		s := newLineStack(t, 1, 20*time.Millisecond)
		if bad := burst(s.client(t, 0, "user-a"), "task_list", n)(); len(bad) > 0 {
			t.Errorf("burst of %d: %d refused, first: %s", n, len(bad), bad[0])
		}
		if peak := s.rest.highest(); peak > 8 {
			t.Errorf("burst of %d: %d calls on PostgREST at once, want at most 8", n, peak)
		}
	}
}

func TestE2EThreeUsersBurstingAcrossReplicasAreServedAndPostgRESTIsNotFlooded(t *testing.T) {
	s := newLineStack(t, 2, 20*time.Millisecond)
	var waits []func() []string
	for i, sub := range []string{"user-a", "user-b", "user-c"} {
		waits = append(waits, burst(s.client(t, i%2, sub), "task_list", 30))
	}
	for _, wait := range waits {
		if bad := wait(); len(bad) > 0 {
			t.Errorf("%d refused, first: %s", len(bad), bad[0])
		}
	}
	if peak := s.rest.highest(); peak > 8 {
		t.Errorf("%d calls on PostgREST at once over both replicas, want at most 8", peak)
	}
}

func TestE2EOneUsersSlowBurstDoesNotHoldBackAnothersCall(t *testing.T) {
	s := newLineStack(t, 1, 0)
	s.rest.held["user-a"] = true
	a, b := s.client(t, 0, "user-a"), s.client(t, 0, "user-b")
	wait := burst(a, "task_list", 20)
	eventually(t, "user-a filled what one user may hold", func() bool { return s.rest.count("user-a") >= 7 })
	start := time.Now()
	if msg := callOnce(context.Background(), b, "task_list"); msg != "" {
		t.Errorf("user-b was refused: %s", msg)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("user-b waited %v behind user-a", took)
	}
	s.rest.release()
	if bad := wait(); len(bad) > 0 {
		t.Errorf("user-a: %d refused, first: %s", len(bad), bad[0])
	}
}

func TestE2ESlowFunctionsDoNotHoldBackQuickReads(t *testing.T) {
	s := newLineStack(t, 1, 0)
	s.functions.held["user-a"] = true
	cs := s.client(t, 0, "user-a")
	wait := burst(cs, "summarise_week", 10)
	eventually(t, "the functions are running", func() bool { return s.functions.count("user-a") == 10 })
	start := time.Now()
	if msg := callOnce(context.Background(), cs, "task_list"); msg != "" {
		t.Errorf("the read was refused: %s", msg)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("the read waited %v behind slow functions", took)
	}
	s.functions.release()
	if bad := wait(); len(bad) > 0 {
		t.Errorf("functions: %d refused, first: %s", len(bad), bad[0])
	}
}

// A plan whose PostgREST has one connection still serves a burst, one call at a time.
func TestE2EABurstIsServedThroughOnePostgRESTConnection(t *testing.T) {
	s := newLineStack(t, 1, 10*time.Millisecond, func(c *config.Config) { c.AppMCPRestCalls = 1 })
	if bad := burst(s.client(t, 0, "user-a"), "task_list", 30)(); len(bad) > 0 {
		t.Errorf("%d refused, first: %s", len(bad), bad[0])
	}
	if peak := s.rest.highest(); peak != 1 {
		t.Errorf("%d calls at once, want 1", peak)
	}
}

// PostgREST has 10 connections. With the app MCP as busy as it can be, the app's own reads find one free.
func TestE2ETheNormalAPIIsNotSlowedByABusyAppMCP(t *testing.T) {
	s := newLineStack(t, 1, 0)
	s.rest.held["user-a"], s.rest.held["user-b"] = true, true
	waits := []func() []string{burst(s.client(t, 0, "user-a"), "task_list", 30), burst(s.client(t, 0, "user-b"), "task_list", 30)}
	eventually(t, "the app MCP is at its most", func() bool { return s.rest.count("user-a")+s.rest.count("user-b") == 8 })
	token := signUser(t, "app-user")
	// The app MCP keeps its turns throughout, so a read that needed one would wait the full 5 seconds.
	for range 20 {
		start := time.Now()
		req, _ := http.NewRequest(http.MethodGet, s.gateway.URL+"/rest/v1/task", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if took := time.Since(start); resp.StatusCode != http.StatusOK || took > 4*time.Second {
			t.Errorf("a normal read: %d after %v", resp.StatusCode, took)
		}
	}
	if peak := s.rest.highest(); peak > 9 {
		t.Errorf("%d on PostgREST at once, want the app MCP's 8 and the one normal read", peak)
	}
	s.rest.release()
	for _, wait := range waits {
		if bad := wait(); len(bad) > 0 {
			t.Errorf("%d refused, first: %s", len(bad), bad[0])
		}
	}
}

func signUser(t *testing.T, sub string) string {
	t.Helper()
	return signApp(t, jwt.MapClaims{"sub": sub, "role": "authenticated", "aud": "authenticated", "exp": time.Now().Add(time.Minute).Unix()})
}

// What the agent reads when its call never got a turn.
func TestE2EARefusalByTheLineIsWordsWithTheNumber(t *testing.T) {
	s := newLineStack(t, 1, 0)
	s.rest.held["user-a"] = true
	cs := s.client(t, 0, "user-a")
	wait := burst(cs, "task_list", 30)
	eventually(t, "user-a filled what one user may run", func() bool { return s.rest.count("user-a") == 7 })
	eventually(t, "the other 23 wait", func() bool { return s.mcp.line.rest.waitingNow() == 23 })
	got := callOnce(context.Background(), cs, "task_list")
	for _, want := range []string{"did not run", "already has 30 calls running or waiting", "Wait about 1 second, then", "[too_many_calls]"} {
		if !strings.Contains(got, want) {
			t.Errorf("the refusal %q does not say %q", got, want)
		}
	}
	s.rest.release()
	if bad := wait(); len(bad) > 0 {
		t.Errorf("%d refused, first: %s", len(bad), bad[0])
	}
}

// An agent that hangs up takes its calls out of the line at the gateway, through the MCP. It is a bare
// HTTP client, since the SDK's keeps the connection open when a call is given up.
func TestE2EAnAgentThatHangsUpTakesItsWaitingCallsWithIt(t *testing.T) {
	s := newLineStack(t, 1, 0)
	s.rest.held["user-a"] = true
	token := signApp(t, appClaims(withClaim("sub", "user-a")))
	ctx, hangUp := context.WithCancel(t.Context())
	defer hangUp()
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); rawToolCall(ctx, s.replicas[0].URL, token) }()
	}
	eventually(t, "user-a filled what one user may run", func() bool { return s.rest.count("user-a") == 7 })
	eventually(t, "the other 13 wait", func() bool { return s.mcp.line.rest.waitingNow() == 13 })
	hangUp()
	wg.Wait()
	eventually(t, "the line is empty", func() bool { return s.mcp.line.rest.waitingNow() == 0 })
	s.rest.release()
	time.Sleep(100 * time.Millisecond)
	if n := s.rest.count("user-a"); n != 7 {
		t.Errorf("%d calls reached PostgREST, want only the 7 that were running when the agent hung up", n)
	}
}

func rawToolCall(ctx context.Context, server, token string) {
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task_list","arguments":{}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/mcp/v1", strings.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
}
