package appmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/proxy"
)

// behindALine is the manifest as a gateway that keeps a line answers it.
func behindALine(manifest string) string {
	return strings.Replace(manifest, `"models":`, `"line": {"version": 1}, "models":`, 1)
}

const (
	noTurnBody = `{"error":"too_many_calls","reason":"wait_expired","lane":"data","limit":8,"message":"the project was busy for the whole 5 seconds this call waited: it runs at most 8 calls of this kind at once"}`
	// refusedMark is how the gateway marks a refusal of its own.
	refusedMark = "X-Supatype-App-Line-Refused"
	// rowsBody is a list a data call can answer with.
	rowsBody = `[{"id":"1"}]`
)

// The gateway and this service roll out apart. In front of a gateway that keeps no line, these caps are all
// that stands between a burst and its database, so they must be the old ones.
func TestInFrontOfAGatewayWithNoLineTheOldCapsHold(t *testing.T) {
	r := newRig(t, nil)
	tok := token(t, "u1", nil)
	cs := r.connect(t, tok)
	release, done := blocked(t, r, cs, tok, 2)
	defer func() { release(); done.Wait() }()
	if res := call(t, cs, "task_list", nil); !res.IsError || !strings.Contains(textOf(res), "at most 2 at once") {
		t.Fatalf("third call = %v %q, want the cap of 2", res.IsError, textOf(res))
	}
}

func TestBehindALineABurstIsPassedOnAndThisServiceStillBoundsItself(t *testing.T) {
	r := newRig(t, func(d *Deps) { d.Line = LineCaps{PerUser: 30, PerProject: 40} })
	// The project's own in-flight caps are the gateway's to keep.
	r.gw.manifest = behindALine(manifestWithLimits(`{"per_user_in_flight": 4, "per_project_in_flight": 4}`))
	r.gw.verifyBody = `{"sub":"u2","email":"e","client_id":"c","scopes":["mcp:read"]}`
	other := r.connect(t, token(t, "u2", nil))
	r.gw.verifyBody = `{"sub":"u1","email":"e","client_id":"c","scopes":["mcp:read"]}`
	tok := token(t, "u1", nil)
	cs := r.connect(t, tok)
	release, done := blocked(t, r, cs, tok, 30)
	defer func() { release(); done.Wait() }()
	if res := call(t, cs, "task_list", nil); !res.IsError || !strings.Contains(textOf(res), "this user (at most 30 at once)") {
		t.Errorf("the 31st call = %v %q, want this service's own cap", res.IsError, textOf(res))
	}
	if res := call(t, other, "task_list", nil); res.IsError {
		t.Errorf("another user was refused: %s", textOf(res))
	}
}

func TestTheDefaultLineCapsLetThreeUsersBurstThirtyEach(t *testing.T) {
	l, caps := newCallLimits(), newLimitPolicy(DefaultLimits(), Limits{}, LineCaps{}, nil).forManifest(testTenant, parseLined(t))
	for _, sub := range []string{"a", "b", "c"} {
		for i := range 30 {
			if _, refused := l.admit(callerNamed(sub), time.Now(), caps); refused != "" {
				t.Fatalf("%s call %d: %s", sub, i+1, refused)
			}
		}
	}
	if caps.PerUserPerMinute != 60 {
		t.Errorf("a line changes what is in flight and not the rate, got %d a minute", caps.PerUserPerMinute)
	}
}

func parseLined(t *testing.T) Manifest {
	t.Helper()
	mf := parseManifest(t)
	mf.Line.Version = 1
	return mf
}

func callerNamed(sub string) mcpserver.Caller {
	c := testCaller
	c.Sub = sub
	return c
}

// A refused call has done nothing, so it costs nothing of the user's minute, whoever refused it.
func TestARefusedCallDoesNotCountAgainstTheMinute(t *testing.T) {
	now := time.Now()
	for name, caps := range map[string]Limits{
		"for the user's calls in flight":    {PerUserInFlight: 1, PerUserPerMinute: 2, PerProjectInFlight: 9},
		"for the project's calls in flight": {PerUserInFlight: 9, PerUserPerMinute: 2, PerProjectInFlight: 1},
	} {
		l := newCallLimits()
		first, _ := l.admit(testCaller, now, caps)
		for range 5 {
			if _, refused := l.admit(testCaller, now, caps); !strings.Contains(refused, "in flight") {
				t.Fatalf("%s: refused = %q", name, refused)
			}
		}
		first.release()
		second, refused := l.admit(testCaller, now, caps)
		if refused != "" {
			t.Fatalf("%s: five refused calls used up the minute: %s", name, refused)
		}
		second.release()
		if _, refused := l.admit(testCaller, now, caps); !strings.Contains(refused, "more than 2 tool calls a minute") {
			t.Errorf("%s: the third call that ran = %q, want the rate", name, refused)
		}
		if len(l.user.n)+len(l.project.n) != 0 {
			t.Errorf("%s: a call refused for its rate kept its slots", name)
		}
	}
}

func TestACallTheLineRefusedIsWordsAThrottleAndNotCounted(t *testing.T) {
	r := newRig(t, func(d *Deps) { d.Limits.PerUserPerMinute = 1 })
	r.gw.manifest = behindALine(testManifest)
	cs := r.connect(t, token(t, "u1", nil))
	r.gw.restStatus, r.gw.restBody, r.gw.restHeader = http.StatusTooManyRequests, noTurnBody, http.Header{"Retry-After": {"5"}, refusedMark: {"true"}}
	for range 3 {
		res := call(t, cs, "task_list", nil)
		want := "this call did not run, so nothing was read or written: the project was busy for the whole 5 seconds this call waited: " +
			"it runs at most 8 calls of this kind at once. Wait about 5 seconds, then send the same call again [too_many_calls]"
		if !res.IsError || textOf(res) != want {
			t.Fatalf("refusal = %v %q, want %q", res.IsError, textOf(res), want)
		}
	}
	for _, e := range r.audit.all() {
		if e.Result != mcpserver.ResultThrottled {
			t.Errorf("audited as %s, want throttled", e.Result)
		}
	}
	r.gw.restStatus, r.gw.restBody = http.StatusOK, rowsBody
	if res := call(t, cs, "task_list", nil); res.IsError {
		t.Errorf("the one call of the minute was used up by refusals: %s", textOf(res))
	}
	if res := call(t, cs, "task_list", nil); !res.IsError || !strings.Contains(textOf(res), "a minute") {
		t.Errorf("a call that ran must count: %q", textOf(res))
	}
}

// Another 429, or a line's refusal with no Retry-After, is still words and never a promise about time.
func TestOther429sAreNotTheLines(t *testing.T) {
	resp := mcpserver.UpstreamResponse{Status: 429, Header: http.Header{}, Body: []byte(`{"error":"rate_limited"}`)}
	if got := refusal(resp, "t"); got.NoTurn || !strings.Contains(got.Msg, "429") {
		t.Errorf("refusal = %+v", got)
	}
	resp.Body = []byte(noTurnBody)
	if got := refusal(resp, "t"); got.NoTurn || strings.Contains(got.Msg, "did not run") {
		t.Errorf("a refusal without the gateway's mark was believed: %+v", got)
	}
	resp.Header.Set(refusedMark, "true")
	if got := refusal(resp, "t"); !got.NoTurn || strings.Contains(got.Msg, "Wait about") {
		t.Errorf("refusal = %+v", got)
	}
}

// A tool that made two gateway calls could have its second refused by the line with the first one written.
// So no tool makes more than one: what takes several steps is one call to a route that does it in one
// transaction. A new tool that breaks this fails here.
func TestEveryToolMakesOneGatewayCall(t *testing.T) {
	calls := map[string]map[string]args{
		testManifest: {
			"task_list": {}, "task_get": {"id": "1"}, "task_create": {"title": "x"}, "task_update": {"id": "1", "title": "x"},
			"task_delete": {"id": "1", "confirm": true}, "page_publish": {"id": "1"},
			"note_list": {}, "note_get": {"id": "1"}, "page_list": {}, "page_get": {"id": "1"}, "page_delete": {"id": "1"},
		},
		bulkManifest: {"task_bulk": {"records": []any{args{"external_id": "a", "title": "x"}, args{"external_id": "b", "title": "y"}}}},
		draftsManifest: {
			"doc_create": {"title": "x"}, "doc_update": {"id": "1", "title": "x"}, "doc_publish": {"id": "1"},
		},
		nestedManifest: {
			"interface_create": {"name": "x", "fields": []any{args{"name": "a", "type": "text"}, args{"name": "b", "type": "text"}}},
			"interface_update": {"id": "1", "fields": args{
				"create": []any{args{"name": "a", "type": "text"}}, "delete": []any{args{"id": "2"}},
			}, "confirm": true},
		},
		string(readFixture(t, "mcp-app-tools-manifest.json")): nil,
	}
	covered, listed := map[string]bool{"whoami": true}, map[string]bool{}
	for manifest, tools := range calls {
		r := newRig(t, func(d *Deps) { d.Limits.PerUserPerMinute = 1000 })
		r.gw.manifest = manifest
		cs := r.connect(t, token(t, "u1", nil))
		for name := range toolNames(t, cs) {
			listed[kindOf(name)] = true
		}
		if tools == nil {
			tools = customCalls(t, manifest)
		}
		for name, in := range tools {
			covered[kindOf(name)] = true
			before := r.gw.dataCalls()
			_ = call(t, cs, name, in)
			if n := r.gw.dataCalls() - before; n != 1 {
				t.Errorf("%s made %d gateway calls, want 1", name, n)
			}
		}
	}
	for kind := range listed {
		if !covered[kind] {
			t.Errorf("no call of a %s tool is made here: add one", kind)
		}
	}
}

// kindOf is the last word of a tool's name, which for a generated tool is what it does.
func kindOf(tool string) string { return tool[strings.LastIndex(tool, "_")+1:] }

// customCalls is a call of each custom tool of the manifest, confirmed where it asks first.
func customCalls(t *testing.T, manifest string) map[string]args {
	t.Helper()
	var mf Manifest
	if err := json.Unmarshal([]byte(manifest), &mf); err != nil || len(mf.Tools) == 0 {
		t.Fatalf("no custom tools in the fixture: %v", err)
	}
	out := map[string]args{}
	for _, tool := range mf.Tools {
		out[tool.Name] = args{}
		if tool.Confirm {
			out[tool.Name] = args{"confirm": true}
		}
	}
	return out
}

// dataCalls is how many calls reached the gateway apart from the short ones made for every request.
func (g *fakeGateway) dataCalls() int {
	return g.total() - len(g.seen(verifyPath)) - len(g.seen(modelsPath)) - len(g.seen(keyPath)) - len(g.seen(originsPath))
}

func TestACallEndsWhenTheAgentHangsUp(t *testing.T) {
	client, hangUp := context.WithCancel(t.Context())
	ctx, done := toolSet{client: client}.whileConnected(t.Context())
	defer done()
	hangUp()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Error("the call outlived the agent")
	}
	free, end := toolSet{}.whileConnected(t.Context())
	if free.Err() != nil {
		t.Error("a call tied to nothing was ended")
	}
	end()
}

// A function that answers 429 with the gateway's own code ran, whatever it says.
func TestAFunctionsOwn429IsNotSaidNotToHaveRun(t *testing.T) {
	got, err := gatewayClient{data: answering{mcpserver.UpstreamResponse{
		Status: 429, Header: http.Header{proxy.AppMCPFunctionAnswerHeader: {"true"}}, Body: []byte(`{"error":"too_many_calls"}`),
	}}}.tool(t.Context(), testCaller, "x", nil)
	if err == nil || strings.Contains(err.Error(), "did not run") || resultOf(err) == mcpserver.ResultThrottled {
		t.Errorf("answer = %+v, %v", got, err)
	}
}

// answering is a gateway with one answer.
type answering struct{ resp mcpserver.UpstreamResponse }

func (a answering) Do(context.Context, mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
	return a.resp, nil
}

func TestARefusalAfterABeforeHookIsWordedAsOne(t *testing.T) {
	body := strings.Replace(noTurnBody, `"limit":8`, `"limit":8,"before_hook_ran":true`, 1)
	got := refusal(mcpserver.UpstreamResponse{Status: 429, Header: http.Header{refusedMark: {"true"}, "Retry-After": {"5"}}, Body: []byte(body)}, "a-token")
	if strings.Contains(got.Msg, "send the same call again") {
		t.Errorf("the hook would run again: %q", got.Msg)
	}
	if !got.NoTurn || strings.Contains(got.Msg, "did not run") || !strings.HasPrefix(got.Msg, "nothing was written by this call: ") {
		t.Errorf("refusal = %+v", got)
	}
}

func TestAStepUpAfterABeforeHookSaysTheHookRan(t *testing.T) {
	step := http.Header{"Www-Authenticate": {`Bearer error="insufficient_scope"`}}
	for body, want := range map[string]bool{`{"error":"insufficient_scope","before_hook_ran":true,"message":"the hook had run"}`: true, `{"error":"insufficient_scope"}`: false} {
		got := refusal(mcpserver.UpstreamResponse{Status: 403, Header: step, Body: []byte(body)}, "a-token").Msg
		if !strings.Contains(got, "mcp:write") || strings.Contains(got, "the hook had run") != want {
			t.Errorf("%s: %q", body, got)
		}
	}
	got := refusal(mcpserver.UpstreamResponse{Status: 401, Body: []byte(`{"error":"invalid_token","before_hook_ran":true,"message":"the hook had run"}`)}, "a-token").Msg
	if !strings.Contains(got, "sign in again: the hook had run") {
		t.Errorf("another refusal: %q", got)
	}
}

// Three users at their own cap must leave room for the first call of others.
func TestAProjectKeepsRoomForUsersWithNothingInFlight(t *testing.T) {
	l, caps := newCallLimits(), newLimitPolicy(Limits{PerUserInFlight: 2, PerUserPerMinute: 1000, PerProjectInFlight: 64}, Limits{}, LineCaps{}, nil).forManifest(testTenant, parseLined(t))
	now := time.Now()
	for _, sub := range []string{"a", "b", "c", "d"} {
		for range 40 {
			_, _ = l.admit(callerNamed(sub), now, caps)
		}
	}
	for i := range 30 {
		if _, refused := l.admit(callerNamed(fmt.Sprintf("new-%d", i)), now, caps); refused != "" {
			t.Fatalf("new user %d: %s", i+1, refused)
		}
	}
	if _, refused := l.admit(callerNamed("new-0"), now, caps); !strings.Contains(refused, "this project") {
		t.Errorf("a second call = %q, want the project's cap", refused)
	}
}

// A refused call costs nothing of the minute, so what stops a client that ignores refusals is this.
func TestRefusedCallsUseUpTheAttempts(t *testing.T) {
	now := time.Now()
	l, caps := newCallLimits(), Limits{PerUserInFlight: 1, PerUserPerMinute: 4, PerProjectInFlight: 9}
	first, _ := l.admit(testCaller, now, caps)
	for i := range 19 {
		if _, refused := l.admit(testCaller, now, caps); !strings.Contains(refused, "in flight") {
			t.Fatalf("attempt %d = %q", i+2, refused)
		}
	}
	first.release()
	if _, refused := l.admit(testCaller, now, caps); !strings.Contains(refused, "more than 20 tool calls") {
		t.Errorf("attempt 21 = %q, want the ceiling on attempts", refused)
	}
	if _, refused := l.admit(callerNamed("other"), now, caps); refused != "" {
		t.Errorf("another user: %s", refused)
	}
	if _, refused := l.admit(testCaller, now.Add(61*time.Second), caps); refused != "" {
		t.Errorf("a minute later: %s", refused)
	}
}

func TestTheGatewayIsToldHowLongACallMayWait(t *testing.T) {
	for wait, want := range map[time.Duration]string{5 * time.Second: "5", 0: ""} {
		r := newRig(t, func(d *Deps) { d.LineWait = wait })
		call(t, r.connect(t, token(t, "u1", nil)), "task_list", nil)
		if got := r.gw.seen("/rest/v1/task")[0].Header.Get("X-Supatype-App-Line-Wait"); got != want {
			t.Errorf("allowing for %v the header is %q, want %q", wait, got, want)
		}
	}
}

// watchEnd has the gateway hold every read, and reports on ended whether its caller went away meanwhile.
func (g *fakeGateway) watchEnd() (running chan struct{}, ended chan bool) {
	running, ended = make(chan struct{}), make(chan bool, 1)
	serve := g.srv.Config.Handler
	g.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.URL.Path, "/rest/v1/") {
			serve.ServeHTTP(w, req)
			return
		}
		_, _ = io.ReadAll(req.Body)
		close(running)
		select {
		case <-req.Context().Done():
			ended <- true
		case <-time.After(700 * time.Millisecond):
			ended <- false
		}
	})
	return running, ended
}

// A gateway that keeps a line goes on with a call that has its turn when its caller hangs up. One from before
// the line stops it, and a write it stops may have been made without its after hook.
func TestOnlyAGatewayWithALineIsToldThatTheAgentHungUp(t *testing.T) {
	for name, c := range map[string]struct {
		manifest string
		ended    bool
	}{"a gateway with a line": {behindALine(testManifest), true}, "one from before it": {testManifest, false}} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil)
			r.gw.manifest = c.manifest
			running, ended := r.gw.watchEnd()
			ctx, hangUp := context.WithCancel(t.Context())
			go r.listTasks(ctx, token(t, "u1", nil))
			<-running
			hangUp()
			if got := <-ended; got != c.ended {
				t.Errorf("the gateway's call was ended = %v, want %v", got, c.ended)
			}
		})
	}
}

// listTasks calls task_list on a request that ends with ctx.
func (r *rig) listTasks(ctx context.Context, tok string) {
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task_list","arguments":{}}}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, r.srv.URL+"/mcp/v1", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if resp, err := (bearer{token: tok, headers: r.kong}).RoundTrip(req); err == nil {
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
}
