package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
)

// What a call may count on once it has its turn, and what is asked of it again before it runs.

// hookedManifest is the line's manifest with one hook on the task table.
func hookedManifest(event string) *proxy.RouteManifest {
	m := lineManifest()
	m.Hooks = map[string]proxy.TableHooks{"task": {event: proxy.HookConfig{Function: "on-task", TimeoutMs: 5000}}}
	return m
}

// PostgREST does not stop when its client goes, so a call that gave its turn back on a hang-up would let
// the next one in on top of it.
func TestE2ECallsHungUpOnKeepTheirTurnsUntilPostgRESTIsDone(t *testing.T) {
	s := newLineStack(t, 1, 0)
	s.rest.held["user-a"] = true
	token := signApp(t, appClaims(withClaim("sub", "user-a")))
	for range 4 {
		before := s.rest.count("user-a")
		ctx, hangUp := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		for range 7 {
			wg.Add(1)
			go func() { defer wg.Done(); rawToolCall(ctx, s.replicas[0].URL, token) }()
		}
		eventually(t, "the round runs or waits", func() bool {
			return s.rest.count("user-a")-before+s.mcp.line.rest.waitingNow() == 7
		})
		hangUp()
		wg.Wait()
		eventually(t, "nobody waits", func() bool { return s.mcp.line.rest.waitingNow() == 0 })
	}
	if peak := s.rest.highest(); peak > 7 {
		t.Errorf("%d calls ran on PostgREST at once for one user, want at most 7", peak)
	}
	if running, _, _, _ := s.mcp.line.rest.counts(); running != 7 {
		t.Errorf("the lane counts %d running while PostgREST works on 7", running)
	}
	s.rest.release()
	eventually(t, "the turns are given back", func() bool { running, _, _, _ := s.mcp.line.rest.counts(); return running == 0 })
}

// The write is committed, so its after hook is owed whether or not the agent is there to hear of it.
func TestE2EAWriteHungUpOnStillRunsItsAfterHook(t *testing.T) {
	s := newLineStackOf(t, hookedManifest("afterChange"), 1, 0)
	s.rest.held["user-a"] = true
	ctx, hangUp := context.WithCancel(t.Context())
	defer hangUp()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.gateway.URL+"/rest/v1/task?select=id", nil)
	if err != nil {
		t.Fatal(err)
	}
	proven(signApp(t, appClaims(withClaim("sub", "user-a"))), testMCPKey, `{"title":"x"}`)(req)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	eventually(t, "the write is running", func() bool { return s.rest.count("user-a") == 1 })
	hangUp()
	time.Sleep(50 * time.Millisecond)
	s.rest.release()
	eventually(t, "the after hook has run", func() bool { return s.functions.count("") == 1 })
}

// switchedOff is the runtime switch with everything turned off once it is set.
type switchedOff struct{ atomic.Bool }

func (s *switchedOff) Get(context.Context, string) (apiconfig.MCPSwitch, error) {
	if s.Load() {
		return apiconfig.MCPSwitch{"*": {All: true}}, nil
	}
	return nil, nil
}

func TestWhatIsSwitchedOffOrPushedDuringTheWaitDoesNotRun(t *testing.T) {
	narrowed := lineManifest()
	narrowed.MCPApp.Models, narrowed.MCPApp.Tools = nil, nil
	for _, c := range lineCalls {
		for name, change := range map[string]func(*lineRig, *switchedOff){
			"switched off": func(_ *lineRig, off *switchedOff) { off.Store(true) },
			"pushed": func(r *lineRig, _ *switchedOff) {
				r.mcp.manifestFor = func(*http.Request) *proxy.RouteManifest { return narrowed }
			},
		} {
			t.Run(c.name+" "+name, func(t *testing.T) {
				r, off := newLineRig(t, lineManifest()), &switchedOff{}
				r.mcp.switches = off
				l := c.lane(r.mcp)
				empty := fill(t, l)
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() { done <- r.send(t, c) }()
				eventually(t, "the call is waiting", func() bool { return l.waitingNow() == 1 })
				change(r, off)
				empty()
				if rec := <-done; bodyOf(rec.Body.Bytes())["error"] != "not_exposed" {
					t.Errorf("answer %d %s, want not_exposed", rec.Code, rec.Body)
				}
				if n := r.ran(); n != 0 {
					t.Errorf("%d things ran", n)
				}
				assertEmpty(t, l)
			})
		}
	}
}

// An MCP from before the line stops listening at 15 seconds, and the work may take 13 of them.
func TestACallerThatDoesNotAllowForTheWaitIsNotKeptWaiting(t *testing.T) {
	for name, c := range map[string]struct {
		header        string
		atLeast, most time.Duration
	}{
		"says nothing":        {"", 900 * time.Millisecond, 1500 * time.Millisecond},
		"says it allows 2s":   {"2", 1900 * time.Millisecond, 3 * time.Second},
		"says what is no sum": {"lots", 900 * time.Millisecond, 1500 * time.Millisecond},
		"forges an hour":      {"3600", 2400 * time.Millisecond, 3500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			r := newLineRig(t, lineManifest())
			r.mcp.line.rest.maxWait = 2500 * time.Millisecond
			defer fill(t, r.mcp.line.rest)()
			start := time.Now()
			rec := r.do(http.MethodGet, "/rest/v1/task?select=id", func(req *http.Request) {
				proven(signApp(t, appClaims()), testMCPKey, "")(req)
				if c.header != "" {
					req.Header.Set("X-Supatype-App-Line-Wait", c.header)
				}
			})
			if took := time.Since(start); rec.Code != http.StatusTooManyRequests || took < c.atLeast || took > c.most {
				t.Errorf("%d after %v, want 429 between %v and %v", rec.Code, took, c.atLeast, c.most)
			}
		})
	}
}

func TestASlowAfterHookDoesNotHoldPostgREST(t *testing.T) {
	s := newLineStackOf(t, hookedManifest("afterChange"), 1, 0, func(c *config.Config) { c.AppMCPRestCalls = 1 })
	s.functions.held[""] = true
	write := make(chan int, 1)
	go func() { write <- s.write(t, "user-a") }()
	eventually(t, "the after hook is running", func() bool { return s.functions.count("") == 1 })
	start := time.Now()
	if msg := callOnce(context.Background(), s.client(t, 0, "user-b"), "task_list"); msg != "" {
		t.Errorf("a read was refused: %s", msg)
	}
	if took := time.Since(start); took > 700*time.Millisecond {
		t.Errorf("a read waited %v for a hook while PostgREST was idle", took)
	}
	s.functions.release()
	if code := <-write; code != http.StatusOK {
		t.Errorf("the write answered %d", code)
	}
}

// write creates a task straight at the gateway and returns the status.
func (s *lineStack) write(t *testing.T, sub string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, s.gateway.URL+"/rest/v1/task?select=id", nil)
	if err != nil {
		t.Error(err)
		return 0
	}
	proven(signApp(t, appClaims(withClaim("sub", sub))), testMCPKey, `{"title":"x"}`)(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// The hook that runs before a write has run by the time the write waits, so "nothing ran" would be untrue.
func TestARefusalAfterABeforeHookSaysTheHookRan(t *testing.T) {
	r := newLineRig(t, hookedManifest("beforeChange"))
	r.mcp.line.rest.maxWait = 10 * time.Millisecond
	defer fill(t, r.mcp.line.rest)()
	for _, c := range []struct {
		call lineCall
		ran  bool
	}{{lineCalls[1], true}, {lineCalls[0], false}} {
		rec := r.send(t, c.call)
		body := bodyOf(rec.Body.Bytes())
		message, _ := body["message"].(string)
		if rec.Code != http.StatusTooManyRequests || (body["before_hook_ran"] == true) != c.ran || strings.Contains(message, "before hook") != c.ran {
			t.Errorf("%s: %d %v, want before_hook_ran %v", c.call.name, rec.Code, body, c.ran)
		}
	}
}

func TestAPanicInTheRecheckGivesTheTurnBack(t *testing.T) {
	for _, c := range lineCalls {
		t.Run(c.name, func(t *testing.T) {
			r := newLineRig(t, lineManifest())
			l := c.lane(r.mcp)
			empty := fill(t, l)
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { _ = recover() }()
				r.send(t, c)
			}()
			eventually(t, "the call is waiting", func() bool { return l.waitingNow() == 1 })
			r.mcp.sessions = func(context.Context, string) error { panic("session store") }
			empty()
			<-done
			assertEmpty(t, l)
		})
	}
}

// Four users with thirty calls each fill every place, and somebody new still gets one.
func TestAUserWithNothingInFlightFindsAPlaceInAFullLine(t *testing.T) {
	l := testLane(1)
	held := mustEnter(t, l, "x")
	var last *laneWaiter
	for _, u := range []struct {
		sub string
		n   int
	}{{"a", 23}, {"b", 30}, {"c", 23}, {"d", 24}} {
		for range u.n {
			w, _, ref := l.join(visitor{sub: u.sub}, projectCaps{})
			if ref != nil {
				t.Fatalf("%s refused: %+v", u.sub, ref)
			}
			if u.sub == "b" {
				last = w
			}
		}
	}
	if _, _, ref := l.join(visitor{sub: "e"}, projectCaps{}); ref != nil {
		t.Fatalf("a user with nothing in flight was refused: %+v", ref)
	}
	select {
	case <-last.decided:
	default:
		t.Error("the newest call of the user with the most should have made room")
	}
	if last.state == hasTurn {
		t.Error("it made room by running")
	}
	if waiting := l.waitingNow(); waiting != 100 {
		t.Errorf("%d waiting, want 100", waiting)
	}
	if _, _, ref := l.join(visitor{sub: "e"}, projectCaps{}); ref == nil || ref.reason != laneFull {
		t.Errorf("a second call of the new user = %+v, want project_full", ref)
	}
	held.leave()
}

// A user held by a cap of their own is not told that the project is busy.
func TestAUserHeldByTheirOwnCapIsToldSo(t *testing.T) {
	r := newLineRig(t, lineManifest())
	l := r.mcp.line.transactions
	l.maxWait = 10 * time.Millisecond
	defer mustEnter(t, l, "user-1").leave()
	body := bodyOf(r.send(t, lineCalls[3]).Body.Bytes())
	message, _ := body["message"].(string)
	if body["reason"] != "user_busy" || body["limit"] != float64(1) || strings.Contains(message, "project was busy") {
		t.Errorf("answer %v, want user_busy with the user's 1", body)
	}
}

// Only the gateway may say that a call had no turn.
func TestTheRefusalIsMarkedAndNoUpstreamCanMarkItsOwn(t *testing.T) {
	const marker = "X-Supatype-App-Line-Refused"
	r := newLineRig(t, lineManifest())
	r.mcp.line.rest.maxWait = 10 * time.Millisecond
	empty := fill(t, r.mcp.line.rest)
	if rec := r.send(t, lineCalls[0]); rec.Header().Get(marker) == "" {
		t.Errorf("a refusal without its mark: %d %v", rec.Code, rec.Header())
	}
	empty()
	forger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(marker, "true")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"too_many_calls"}`))
	}))
	defer forger.Close()
	r.mcp.cfg.PostgRESTURL, r.mcp.cfg.FunctionsWorkerURL = forger.URL, forger.URL
	for _, c := range []lineCall{lineCalls[0], lineCalls[1], lineCalls[2]} {
		if rec := r.send(t, c); rec.Code != http.StatusTooManyRequests || rec.Header().Get(marker) != "" {
			t.Errorf("%s: an upstream's own mark was passed on: %d %v", c.name, rec.Code, rec.Header())
		}
	}
}

func TestACallerThatLeftIsLoggedAsOneThatLeft(t *testing.T) {
	r := newLineRig(t, lineManifest())
	defer fill(t, r.mcp.line.rest)()
	ctx, hangUp := context.WithCancel(t.Context())
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- r.do(http.MethodGet, "/rest/v1/task?select=id", func(req *http.Request) {
			proven(signApp(t, appClaims()), testMCPKey, "")(req)
			*req = *req.WithContext(ctx)
		})
	}()
	eventually(t, "the call is waiting", func() bool { return r.mcp.line.rest.waitingNow() == 1 })
	hangUp()
	if rec := <-done; rec.Code != 499 {
		t.Errorf("status %d, want 499", rec.Code)
	}
}

// A project that asks for more than its gateway runs is told once, and again only when it asks for something
// else.
func TestCapsHeldBelowWhatWasAskedAreLoggedOnce(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	m := lineManifest()
	m.MCPApp.Limits = &proxy.AppMCPLimits{PerProjectInFlight: 40, PerUserInFlight: 4}
	r := newLineRig(t, m)
	told := func() (lines []string) {
		for _, e := range hook.AllEntries() {
			if strings.Contains(e.Message, "app MCP limits above") {
				lines = append(lines, e.Message)
			}
		}
		return lines
	}
	for range 3 {
		r.send(t, lineCalls[0])
	}
	got := told()
	if len(got) != 1 || !strings.Contains(got[0], "per_project_in_flight 40 held at 8 (data)") || strings.Contains(got[0], "(functions)") ||
		!strings.Contains(got[0], "per_user_in_flight 4 held at 1 (transactions)") {
		t.Errorf("logged %q", got)
	}
	r.mcp.logHeldCaps(projectCaps{perProject: 90})
	r.mcp.logHeldCaps(projectCaps{perProject: 2, perUser: 1})
	if got := told(); len(got) != 2 || !strings.Contains(got[1], "90 held at 64 (functions)") {
		t.Errorf("logged %q", got)
	}
}

// changedWhileItWaits sends a call that has to wait, makes a change, and lets the call go on.
func (r *lineRig) changedWhileItWaits(t *testing.T, c lineCall, change func()) *httptest.ResponseRecorder {
	t.Helper()
	l := c.lane(r.mcp)
	empty := fill(t, l)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- r.send(t, c) }()
	eventually(t, "the call is waiting", func() bool { return l.waitingNow() == 1 })
	change()
	empty()
	rec := <-done
	if n := r.ran(); n != 0 {
		t.Errorf("%d things ran", n)
	}
	assertEmpty(t, l)
	return rec
}

func TestASessionThatEndsDuringTheWaitEndsTheCall(t *testing.T) {
	for _, c := range lineCalls {
		t.Run(c.name, func(t *testing.T) {
			r := newLineRig(t, lineManifest())
			rec := r.changedWhileItWaits(t, c, func() {
				r.mcp.sessions = func(context.Context, string) error { return studioauth.ErrSessionEnded }
			})
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("answer %d %s, want 401", rec.Code, rec.Body)
			}
		})
	}
}

// What a call reads, and where a tool runs, were settled before it waited. A push that changes either
// refuses the call, for what was made ready is no longer what the app exposes.
func TestAPushThatChangesWhatWasMadeReadyRefusesTheCall(t *testing.T) {
	narrower, moved := lineManifest(), lineManifest()
	narrower.MCPApp.Models[0].Fields = narrower.MCPApp.Models[0].Fields[:2]
	for i := range moved.MCPApp.Tools {
		if moved.MCPApp.Tools[i].Name == "summarise_week" {
			moved.MCPApp.Tools[i].Backing = proxy.AppMCPToolBacking{Kind: proxy.ToolBackingSQL, Function: "supatype_mcp.summarise"}
		}
	}
	for name, c := range map[string]struct {
		call   lineCall
		pushed *proxy.RouteManifest
	}{
		"fewer fields to read":       {lineCall{method: http.MethodGet, target: "/rest/v1/task", lane: dataLane}, narrower},
		"a function that is SQL now": {lineCalls[2], moved},
	} {
		t.Run(name, func(t *testing.T) {
			r := newLineRig(t, lineManifest())
			rec := r.changedWhileItWaits(t, c.call, func() {
				r.mcp.manifestFor = func(*http.Request) *proxy.RouteManifest { return c.pushed }
			})
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "changed while this call waited") {
				t.Errorf("answer %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestACallMadeToGiveUpItsPlaceIsToldTheLineIsFull(t *testing.T) {
	l := testLane(1, func(c *laneConfig) { c.maxWaiting = 2 })
	held := mustEnter(t, l, "x")
	defer held.leave()
	refused := make(chan *laneRefusal, 2)
	for i := range 2 {
		go func() {
			_, ref := l.enter(t.Context(), visitor{sub: "a"}, projectCaps{}, 200*time.Millisecond)
			refused <- ref
		}()
		eventually(t, "it waits", func() bool { return l.waitingNow() == i+1 })
	}
	if _, _, ref := l.join(visitor{sub: "b"}, projectCaps{}); ref != nil {
		t.Fatalf("a new user was refused: %+v", ref)
	}
	if ref := <-refused; ref == nil || ref.reason != laneFull || ref.limit != 2 {
		t.Errorf("the call that gave way = %+v, want project_full", ref)
	}
	<-refused
}

func TestACallerThatHasAlreadyGoneIsGivenNoTurn(t *testing.T) {
	l := testLane(1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if turn, ref := l.enter(ctx, visitor{sub: "a"}, projectCaps{}, time.Second); turn != nil || ref.reason != laneAbandoned {
		t.Errorf("turn %v, refusal %+v", turn, ref)
	}
	assertEmpty(t, l)
}

// slowHook makes the hook of a write take d, and PostgREST answer 201 with or without a stated length, or 204.
func (s *lineStack) slowHook(d time.Duration, status int, stated bool) {
	s.functions.delay = d
	s.rest.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if status == http.StatusNoContent {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if stated {
			w.Header().Set("Content-Length", "10")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`[{"id":`))
		_ = http.NewResponseController(w).Flush()
		_, _ = w.Write([]byte(`1}]`))
	})
}

// create sends an app MCP write of sub's straight to the gateway, and returns the whole answer.
func (s *lineStack) create(t *testing.T, sub string) (status int, body string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, s.gateway.URL+"/rest/v1/task?select=id", nil)
	proven(signApp(t, appClaims(withClaim("sub", sub))), testMCPKey, `{"title":"x"}`)(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("no answer to the write: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Errorf("the answer was cut short after %q: %v", raw, err)
	}
	return resp.StatusCode, string(raw)
}

// The time a client has for an answer is for the answer. An after hook that ends later than that must not
// cost it the answer to a write that is committed.
func TestE2EAnAfterHookThatOutlastsTheAnswersTimeDoesNotCutItShort(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		stated bool
		body   string
	}{
		"a stated length":  {http.StatusCreated, true, `[{"id":1}]`},
		"no stated length": {http.StatusCreated, false, `[{"id":1}]`},
		"no body":          {http.StatusNoContent, true, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLineStackOf(t, hookedManifest("afterChange"), 1, 0)
			s.mcp.line.rest.maxAnswer = 100 * time.Millisecond
			s.slowHook(700*time.Millisecond, c.status, c.stated)
			start := time.Now()
			if status, body := s.create(t, "user-a"); status != c.status || body != c.body {
				t.Errorf("answer = %d %q", status, body)
			}
			if took := time.Since(start); c.stated && took > 500*time.Millisecond {
				t.Errorf("the client waited %v, for the hook too", took)
			}
			assertEmpty(t, s.mcp.line.rest)
		})
	}
}

// A line with no place left will refuse the write, so its hook must not run first.
func TestE2EAWriteAFullLineRefusesDoesNotRunItsHook(t *testing.T) {
	for _, c := range []struct {
		waiting []string
		reason  string
	}{{[]string{"x", "y"}, laneFull}, {[]string{"user-a", "user-a"}, laneUserFull}} {
		t.Run(c.reason, func(t *testing.T) {
			s := newLineStackOf(t, hookedManifest("beforeChange"), 1, 0)
			var hooks atomic.Int64
			s.runsFunctions(func(string, string) error { hooks.Add(1); return nil })
			l := s.mcp.line.rest
			l.maxWaiting, l.perUser, l.waitingPerUser = 2, 1, 1
			empty := fill(t, l)
			served, turns := queue(t, l, c.waiting...)
			status, raw := s.create(t, "user-a")
			if body := bodyOf([]byte(raw)); status != http.StatusTooManyRequests || body["reason"] != c.reason || body["before_hook_ran"] != nil || hooks.Load() != 0 {
				t.Errorf("answer = %d %s after %d hooks, want %s before any", status, raw, hooks.Load(), c.reason)
			}
			empty()
			for range c.waiting {
				<-served
				(<-turns).leave()
			}
			assertEmpty(t, l)
		})
	}
}

// deadlines is a writer that keeps the last limit set on it.
type deadlines struct {
	*httptest.ResponseRecorder
	last time.Time
}

func (d *deadlines) SetWriteDeadline(at time.Time) error { d.last = at; return nil }

func TestTheServersOwnLimitOnWritingAppliesAgainAfterTheTurn(t *testing.T) {
	r := newLineRig(t, lineManifest())
	for _, timeout := range []time.Duration{0, time.Hour} {
		w := &deadlines{ResponseRecorder: httptest.NewRecorder()}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req = req.WithContext(context.WithValue(req.Context(), http.ServerContextKey, &http.Server{WriteTimeout: timeout, ReadHeaderTimeout: time.Second}))
		r.mcp.inTurn(w, req, turnAsk{lane: r.mcp.line.rest, visitor: visitor{sub: "a"}, wait: time.Second}, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		if timeout == 0 && !w.last.IsZero() || timeout > 0 && time.Until(w.last) < 59*time.Minute {
			t.Errorf("a server that allows %v: the limit is %v", timeout, w.last)
		}
	}
}
