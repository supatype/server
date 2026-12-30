package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

// lineRig is the gateway with its app MCP at hand, so a test can fill a lane and look into it.
type lineRig struct {
	*appRig
	mcp  *appMCP
	pool *countingPool
}

func newLineRig(t *testing.T, manifest *proxy.RouteManifest) *lineRig {
	t.Helper()
	r := &lineRig{pool: &countingPool{}}
	var deps *Deps
	r.appRig = newToolRigWith(t, manifest, newFunctionWorker(t), txwrite.New(txwrite.Config{Pool: r.pool}), func(d *Deps) { deps = d })
	r.mcp = deps.AppMCP
	return r
}

// lineManifest has everything that goes through a lane: data, function and SQL tools, bulk and nested.
func lineManifest() *proxy.RouteManifest {
	m := toolManifest()
	task := &m.MCPApp.Models[0]
	task.Fields = append(task.Fields, proxy.AppMCPField{Name: "external_id", Type: "text", Readable: true, Writable: true})
	task.UpsertKey = "external_id"
	task.Children = []proxy.AppMCPChild{{
		Field: "steps", Table: "step", Schema: "public", ForeignKey: []string{"task_id"}, References: []string{"id"}, Ops: []string{"create"}, Max: 10,
	}}
	m.MCPApp.Models = append(m.MCPApp.Models, proxy.AppMCPModel{
		Model: "Step", Schema: "public", Table: "step", Operations: []string{"read", "create"}, Key: []string{"id"},
		Fields: []proxy.AppMCPField{{Name: "id", Type: "uuid", Readable: true}, {Name: "title", Type: "text", Readable: true, Writable: true}},
	})
	return m
}

// lineCall is one kind of call and the lane it waits in.
type lineCall struct {
	name, method, target, body string
	lane                       func(*appMCP) *lane
}

func dataLane(a *appMCP) *lane        { return a.line.rest }
func functionsLane(a *appMCP) *lane   { return a.line.functions }
func transactionLane(a *appMCP) *lane { return a.line.transactions }

var lineCalls = []lineCall{
	{"a read", http.MethodGet, "/rest/v1/task?select=id", "", dataLane},
	{"a create", http.MethodPost, "/rest/v1/task?select=id", `{"title":"x"}`, dataLane},
	{"a function tool", http.MethodPost, "/app-mcp/tools/summarise_week", `{}`, functionsLane},
	{"a SQL tool", http.MethodPost, "/app-mcp/tools/top_tasks", `{"n":1}`, transactionLane},
	{"a bulk write", http.MethodPost, "/app-mcp/bulk/task", `{"records":[{"external_id":"a"}]}`, transactionLane},
	{"a nested write", http.MethodPost, "/app-mcp/nested/task", `{"op":"create","record":{"title":"x"},"children":{"steps":{"create":[{"title":"s"}]}}}`, transactionLane},
}

func (r *lineRig) send(t *testing.T, c lineCall) *httptest.ResponseRecorder {
	t.Helper()
	return r.do(c.method, c.target, patient(proven(signApp(t, appClaims()), testMCPKey, c.body)))
}

// patient is a call from an MCP that allows for the whole wait.
func patient(call func(*http.Request)) func(*http.Request) {
	return func(req *http.Request) {
		call(req)
		req.Header.Set(proxy.AppMCPLineWaitHeader, "5")
	}
}

// fill takes every turn of a lane for other users and returns what gives them back.
func fill(t *testing.T, l *lane) (empty func()) {
	t.Helper()
	var turns []*laneTurn
	for i := range l.size {
		turns = append(turns, mustEnter(t, l, "other-"+string(rune('a'+i))))
	}
	return func() {
		for _, turn := range turns {
			turn.leave()
		}
	}
}

func (r *lineRig) ran() int {
	r.rig.mu.Lock()
	defer r.rig.mu.Unlock()
	return len(r.rig.hits) + int(r.pool.acquired.Load())
}

func TestEveryKindOfCallWaitsInItsOwnLaneAndRunsInItsTurn(t *testing.T) {
	for _, c := range lineCalls {
		t.Run(c.name, func(t *testing.T) {
			r := newLineRig(t, lineManifest())
			l := c.lane(r.mcp)
			empty := fill(t, l)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- r.send(t, c) }()
			eventually(t, "the call is waiting", func() bool { return l.waitingNow() == 1 })
			if n := r.ran(); n != 0 {
				t.Errorf("%d things ran before the call had its turn", n)
			}
			empty()
			if rec := <-done; rec.Code == http.StatusTooManyRequests || rec.Code == http.StatusUnauthorized {
				t.Errorf("answer %d %s after its turn came", rec.Code, rec.Body)
			}
			assertEmpty(t, l)
		})
	}
}

func TestACallThatGetsNoTurnIsToldWhyWithTheNumberAndRunsNothing(t *testing.T) {
	for _, c := range lineCalls {
		t.Run(c.name, func(t *testing.T) {
			r := newLineRig(t, lineManifest())
			l := c.lane(r.mcp)
			l.maxWait = 10 * time.Millisecond
			defer fill(t, l)()
			rec := r.send(t, c)
			body := bodyOf(rec.Body.Bytes())
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "5" ||
				body["error"] != "too_many_calls" || body["reason"] != "wait_expired" || body["limit"] != float64(l.size) || body["lane"] != l.name {
				t.Fatalf("answer %d %v %v", rec.Code, rec.Header(), body)
			}
			if n := r.ran(); n != 0 {
				t.Errorf("%d things ran for a refused call", n)
			}
		})
	}
}

func TestEachLaneRefusalCarriesItsNumberAndWhenToRetry(t *testing.T) {
	l := testLane(8, func(c *laneConfig) { c.maxWait = 5 * time.Second })
	for _, c := range []struct {
		ref   laneRefusal
		retry string
		say   string
	}{
		{laneRefusal{laneUserFull, 30, 0}, "1", "already has 30 calls running or waiting"},
		{laneRefusal{laneUserBusy, 7, 5 * time.Second}, "1", "own calls were running for the whole 5s this call waited, and one user may run at most 7"},
		{laneRefusal{laneFull, 100, 0}, "5", "100 calls are already waiting in this project"},
		{laneRefusal{laneExpired, 8, 5 * time.Second}, "5", "busy for the whole 5s this call waited: it runs at most 8 calls"},
	} {
		rec := httptest.NewRecorder()
		writeLaneRefusal(rec, l, &c.ref, false)
		body := bodyOf(rec.Body.Bytes())
		message, _ := body["message"].(string)
		if rec.Code != 429 || rec.Header().Get("Retry-After") != c.retry || body["reason"] != c.ref.reason ||
			body["limit"] != float64(c.ref.limit) || !strings.Contains(message, c.say) {
			t.Errorf("%s: %d %v %v", c.ref.reason, rec.Code, rec.Header(), body)
		}
	}
}

// What would be refused anyway is refused at once, and never takes a place from a call that would run.
func TestACallIsJudgedBeforeItMayWait(t *testing.T) {
	r := newLineRig(t, lineManifest())
	for _, l := range []*lane{r.mcp.line.rest, r.mcp.line.functions, r.mcp.line.transactions} {
		defer fill(t, l)()
	}
	good, readOnly := signApp(t, appClaims()), signApp(t, appClaims(withScope("mcp:read")))
	expired := signApp(t, appClaims(withClaim("exp", time.Now().Add(-time.Minute).Unix())))
	for _, c := range []struct {
		name, method, target, body, token, key string
		status                                 int
	}{
		{"a wrong proof", "GET", "/rest/v1/task?select=id", "", good, "another-key", 401},
		{"an expired token", "GET", "/rest/v1/task?select=id", "", expired, testMCPKey, 401},
		{"a table that is not exposed", "GET", "/rest/v1/secrets?select=id", "", good, testMCPKey, 403},
		{"a write with a read token", "POST", "/rest/v1/task?select=id", `{"title":"x"}`, readOnly, testMCPKey, 403},
		{"a tool that is not declared", "POST", "/app-mcp/tools/nope", `{}`, good, testMCPKey, 404},
		{"a tool for admins", "POST", "/app-mcp/tools/admin_report", `{}`, good, testMCPKey, 403},
		{"arguments that are not valid", "POST", "/app-mcp/tools/top_tasks", `{"n":"x"}`, good, testMCPKey, 400},
		{"a bulk body that is not valid", "POST", "/app-mcp/bulk/task", `{"records":[]}`, good, testMCPKey, 400},
		{"a nested body that is not valid", "POST", "/app-mcp/nested/task", `{"op":"create"}`, good, testMCPKey, 400},
	} {
		start := time.Now()
		rec := r.do(c.method, c.target, proven(c.token, c.key, c.body))
		if rec.Code != c.status || time.Since(start) > 2*time.Second {
			t.Errorf("%s: %d %s after %v, want %d at once", c.name, rec.Code, rec.Body, time.Since(start), c.status)
		}
	}
}

func TestTheShortRoutesAndTheProjectsOwnTrafficNeverMeetTheLine(t *testing.T) {
	r := newLineRig(t, lineManifest())
	for _, l := range []*lane{r.mcp.line.rest, r.mcp.line.functions, r.mcp.line.transactions} {
		defer fill(t, l)()
	}
	app := signApp(t, appClaims())
	// What a function tool is given to call the project's API with is a user token like any other.
	user, err := r.mcp.mintToolToken(proxy.AppMCPTool{Name: "summarise_week", Backing: proxy.AppMCPToolBacking{Kind: proxy.ToolBackingFunction}},
		appCaller{claims: appClaims()})
	if err != nil {
		t.Fatal(err)
	}
	asUser := func(body string) func(*http.Request) {
		return func(req *http.Request) { proven(user, testMCPKey, body)(req); req.Header.Del(mcpproof.Header) }
	}
	for _, c := range []struct {
		name, method, target string
		with                 func(*http.Request)
	}{
		{"verify", "GET", "/app-mcp/auth/verify", proven(app, testMCPKey, "")},
		{"models", "GET", "/app-mcp/models", proven(app, testMCPKey, "")},
		{"origins", "GET", "/app-mcp/origins", proven("", testMCPKey, "")},
		{"key", "POST", "/app-mcp/auth/key", proven("", testMCPKey, `{"key":"x"}`)},
		{"the REST API", "GET", "/rest/v1/task", asUser("")},
		{"a REST write", "POST", "/rest/v1/task", asUser(`{"title":"x"}`)},
		{"a function", "POST", "/functions/v1/echo", asUser(`{}`)},
		{"a user's own nested write", "POST", "/nested/v1/task", asUser(`{}`)},
	} {
		start := time.Now()
		rec := r.do(c.method, c.target, c.with)
		if rec.Code == http.StatusTooManyRequests || time.Since(start) > 2*time.Second {
			t.Errorf("%s: %d after %v, want it not to wait", c.name, rec.Code, time.Since(start))
		}
	}
}

func TestWhatChangedDuringTheWaitIsSeenBeforeTheCallRuns(t *testing.T) {
	soon := func() string { return signApp(t, appClaims(withClaim("exp", time.Now().Add(2*time.Second).Unix()))) }
	for _, c := range []struct {
		name   string
		token  func() string
		change func(r *lineRig, off *atomic.Bool)
		status int
	}{
		{"the session ended", func() string { return signApp(t, appClaims()) }, func(r *lineRig, _ *atomic.Bool) {
			r.sessions.mu.Lock()
			defer r.sessions.mu.Unlock()
			r.sessions.ended = map[string]bool{appSessionID: true}
		}, 401},
		{"the token expired", soon, func(*lineRig, *atomic.Bool) { time.Sleep(2100 * time.Millisecond) }, 401},
		{"the app MCP was switched off", func() string { return signApp(t, appClaims()) }, func(_ *lineRig, off *atomic.Bool) { off.Store(true) }, 404},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLineRig(t, lineManifest())
			var off atomic.Bool
			on, gone := lineManifest(), &proxy.RouteManifest{Schema: "public"}
			r.mcp.manifestFor = func(*http.Request) *proxy.RouteManifest {
				if off.Load() {
					return gone
				}
				return on
			}
			empty := fill(t, r.mcp.line.rest)
			token := c.token()
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- r.do(http.MethodGet, "/rest/v1/task?select=id", patient(proven(token, testMCPKey, "")))
			}()
			eventually(t, "the call is waiting", func() bool { return r.mcp.line.rest.waitingNow() == 1 })
			c.change(r, &off)
			empty()
			if rec := <-done; rec.Code != c.status {
				t.Errorf("status %d %s, want %d", rec.Code, rec.Body, c.status)
			}
			if n := r.ran(); n != 0 {
				t.Errorf("the call ran %d times", n)
			}
			assertEmpty(t, r.mcp.line.rest)
		})
	}
}

// A real connection, because only the server can say that a client has gone. The write has a body, which
// the server must have read to its end to notice.
func TestAClientThatDisconnectsWhileWaitingLeavesTheLineAndNothingRuns(t *testing.T) {
	for _, c := range lineCalls {
		t.Run(c.name, func(t *testing.T) {
			r := newLineRig(t, lineManifest())
			srv := httptest.NewServer(r.handler)
			defer srv.Close()
			l := c.lane(r.mcp)
			empty := fill(t, l)
			ctx, hangUp := context.WithCancel(t.Context())
			defer hangUp()
			req, err := http.NewRequestWithContext(ctx, c.method, srv.URL+c.target, nil)
			if err != nil {
				t.Fatal(err)
			}
			proven(signApp(t, appClaims()), testMCPKey, c.body)(req)
			go func() {
				if resp, err := http.DefaultClient.Do(req); err == nil {
					_ = resp.Body.Close()
				}
			}()
			eventually(t, "the call is waiting", func() bool { return l.waitingNow() == 1 })
			hangUp()
			start := time.Now()
			eventually(t, "the call has left", func() bool { return l.waitingNow() == 0 })
			if took := time.Since(start); took > time.Second {
				t.Errorf("it left after %v, want at once", took)
			}
			empty()
			if n := r.ran(); n != 0 {
				t.Errorf("%d things ran for a client that had gone", n)
			}
			assertEmpty(t, l)
		})
	}
}

// serveNext runs one read through the line with next in PostgREST's place.
func (r *lineRig) serveNext(t *testing.T, w http.ResponseWriter, next http.HandlerFunc) {
	t.Helper()
	token := signApp(t, appClaims())
	req := httptest.NewRequest(http.MethodGet, "/rest/v1/task?select=id", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	r.mcp.serveData(w, req, token, dataInTurn(next))
}

func TestAPanicGivesTheTurnBack(t *testing.T) {
	r := newLineRig(t, lineManifest())
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		r.serveNext(t, httptest.NewRecorder(), func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	}()
	assertEmpty(t, r.mcp.line.rest)
}

func TestTheTurnIsHeldUntilTheAnswerHasBeenStreamed(t *testing.T) {
	r := newLineRig(t, lineManifest())
	r.serveNext(t, httptest.NewRecorder(), func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":1},`))
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		if running, _, _, _ := r.mcp.line.rest.counts(); running != 1 {
			t.Errorf("%d turns held in the middle of the answer, want 1", running)
		}
	})
	assertEmpty(t, r.mcp.line.rest)
}

func TestTheModelsAnswerSaysTheGatewayKeepsALine(t *testing.T) {
	r := newLineRig(t, lineManifest())
	rec := r.do(http.MethodGet, "/app-mcp/models", proven(signApp(t, appClaims()), testMCPKey, ""))
	line, _ := bodyOf(rec.Body.Bytes())["line"].(map[string]any)
	if line["version"] != float64(1) {
		t.Errorf("line = %v, want version 1", line)
	}
}

func TestTheLanesFollowTheSettings(t *testing.T) {
	// A small plan: one PostgREST connection and two for transactions.
	line := newCallLine(&config.Config{AppMCPRestCalls: 1, DataPoolMaxConns: 2})
	if line.rest.limit != 1 || line.transactions.limit != 1 || line.functions.limit != 64 {
		t.Errorf("lanes run %d, %d and %d at once, want 1, 1 and 64", line.rest.limit, line.transactions.limit, line.functions.limit)
	}
	line = newCallLine(&config.Config{})
	if line.rest.limit != 8 || line.transactions.limit != 3 || line.functions.userLimit != 10 {
		t.Errorf("defaults: %d, %d, %d a user; want 8, 3 and 10", line.rest.limit, line.transactions.limit, line.functions.userLimit)
	}
	// The transaction path gives a user one connection at a time, so a second turn would only hold it up.
	if line.transactions.userLimit != 1 || line.transactions.userHeld != 30 {
		t.Errorf("transactions: %d at once and %d held for a user, want 1 and 30", line.transactions.userLimit, line.transactions.userHeld)
	}
}

func TestAProjectsOwnLimitsReachTheLanes(t *testing.T) {
	m := lineManifest()
	m.MCPApp.Limits = &proxy.AppMCPLimits{PerUserInFlight: 4, PerProjectInFlight: 6}
	r := newLineRig(t, m)
	if rec := r.send(t, lineCalls[0]); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if l := r.mcp.line.rest; l.limit != 6 || l.userLimit != 4 {
		t.Errorf("%d at once and %d a user, want 6 and 4", l.limit, l.userLimit)
	}
	r.mcp.manifestFor = func(*http.Request) *proxy.RouteManifest { return nil }
	if got := r.mcp.projectCaps(httptest.NewRequest(http.MethodGet, "/", nil)); got != (projectCaps{}) {
		t.Errorf("caps with no manifest = %+v", got)
	}
}

// The MCP stops listening after its upstream timeout. Everything the gateway may spend on a call, the wait
// first, has to fit inside it, or an agent is told a write failed while it is being committed.
func TestTheMCPsTimeoutHoldsTheWaitAndTheWork(t *testing.T) {
	mcp := mcpserver.DefaultUpstreamTimeout + proxy.AppMCPLineWait // cmd/mcp's waitingForATurn, tested there
	for name, work := range map[string]time.Duration{"a function tool": toolFunctionTimeout, "a transaction": txwrite.DefaultBudget().Total} {
		if total := proxy.AppMCPLineWait + work; total >= mcp {
			t.Errorf("%s may take %v with its wait, and the MCP stops at %v", name, total, mcp)
		}
	}
}
