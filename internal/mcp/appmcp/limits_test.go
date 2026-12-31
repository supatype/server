package appmcp

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

func TestTheDefaultLimitsAreTheAgreedOnes(t *testing.T) {
	l := DefaultLimits()
	if l.PerUserInFlight != 2 || l.PerUserPerMinute != 60 || l.PerProjectInFlight != 64 {
		t.Fatalf("defaults = %+v, want 2 in flight and 60 a minute per user, 64 per project", l)
	}
}

// blocked starts n calls that the gateway holds open, and returns once all have reached it.
func blocked(t *testing.T, r *rig, cs *sdk.ClientSession, tok string, n int) (release func(), done *sync.WaitGroup) {
	t.Helper()
	r.gw.blockToken = tok
	r.gw.restDelay = make(chan struct{})
	r.gw.restEntered = make(chan struct{}, n)
	done = &sync.WaitGroup{}
	for range n {
		done.Add(1)
		go func() {
			defer done.Done()
			_, _ = cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "task_list"})
		}()
	}
	for range n {
		select {
		case <-r.gw.restEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("calls did not reach the gateway")
		}
	}
	return func() { close(r.gw.restDelay) }, done
}

func TestAUserOverTheirInFlightCapIsTurnedAwayAtOnce(t *testing.T) {
	r := newRig(t, func(d *Deps) { d.Limits = Limits{PerUserInFlight: 1, PerUserPerMinute: 100, PerProjectInFlight: 10} })
	tok := token(t, "u1", nil)
	cs := r.connect(t, tok)
	release, done := blocked(t, r, cs, tok, 1)

	res := call(t, cs, "task_list", nil)
	if !res.IsError || !strings.Contains(textOf(res), "too many") {
		t.Fatalf("second call = %v %q, want a throttled tool error", res.IsError, textOf(res))
	}
	release()
	done.Wait()
	if res := call(t, cs, "task_list", nil); res.IsError {
		t.Fatalf("after the first finished the user may call again: %s", textOf(res))
	}
	var throttled int
	for _, e := range r.audit.all() {
		if e.Result == mcpserver.ResultThrottled {
			throttled++
		}
	}
	if throttled != 1 {
		t.Errorf("throttled audit entries = %d, want 1", throttled)
	}
}

func TestOneUsersCapDoesNotStopAnotherUser(t *testing.T) {
	r := newRig(t, func(d *Deps) { d.Limits = Limits{PerUserInFlight: 1, PerUserPerMinute: 100, PerProjectInFlight: 10} })
	r.gw.verifyBody = `{"sub":"u2","email":"e","client_id":"c","scopes":["mcp:read","mcp:write"]}`
	other := r.connect(t, token(t, "u2", nil))
	r.gw.verifyBody = `{"sub":"u1","email":"e","client_id":"c","scopes":["mcp:read","mcp:write"]}`
	tok := token(t, "u1", nil)
	cs := r.connect(t, tok)
	release, done := blocked(t, r, cs, tok, 1)
	defer func() { release(); done.Wait() }()
	if res := call(t, other, "task_list", nil); res.IsError {
		t.Fatalf("u2 was refused because of u1: %s", textOf(res))
	}
}

func TestAProjectOverItsInFlightCapIsTurnedAway(t *testing.T) {
	r := newRig(t, func(d *Deps) { d.Limits = Limits{PerUserInFlight: 10, PerUserPerMinute: 100, PerProjectInFlight: 1} })
	r.gw.verifyBody = `{"sub":"u2","email":"e","client_id":"c","scopes":["mcp:read"]}`
	other := r.connect(t, token(t, "u2", nil))
	r.gw.verifyBody = `{"sub":"u1","email":"e","client_id":"c","scopes":["mcp:read"]}`
	tok := token(t, "u1", nil)
	cs := r.connect(t, tok)
	release, done := blocked(t, r, cs, tok, 1)
	defer func() { release(); done.Wait() }()
	res := call(t, other, "task_list", nil)
	if !res.IsError || !strings.Contains(textOf(res), "project") {
		t.Fatalf("a second user in the same project = %v %q, want the project cap", res.IsError, textOf(res))
	}
}

func TestAUserOverTheirPerMinuteRateIsTurnedAwayUntilTheWindowPasses(t *testing.T) {
	now := time.Now()
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	r := newRig(t, func(d *Deps) {
		d.Limits = Limits{PerUserInFlight: 5, PerUserPerMinute: 3, PerProjectInFlight: 10}
		d.Clock = clock
	})
	cs := r.connect(t, token(t, "u1", nil))
	for i := range 3 {
		if res := call(t, cs, "task_list", nil); res.IsError {
			t.Fatalf("call %d inside the rate was refused: %s", i, textOf(res))
		}
	}
	res := call(t, cs, "task_list", nil)
	if !res.IsError || !strings.Contains(textOf(res), "a minute") {
		t.Fatalf("fourth call = %v %q, want the rate refusal", res.IsError, textOf(res))
	}
	mu.Lock()
	now = now.Add(61 * time.Second)
	mu.Unlock()
	if res := call(t, cs, "task_list", nil); res.IsError {
		t.Fatalf("after the window the user may call again: %s", textOf(res))
	}
}

func TestEveryToolCallIsMeteredOnTheAppSurfaceAndAudited(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `[{"id":"1"}]`
	cs := r.connect(t, token(t, "u1", nil))
	call(t, cs, "task_list", nil)
	call(t, cs, "whoami", nil)
	call(t, cs, "task_create", args{"title": "x", "status": "bad"}) // refused: counted, never reaches the gateway

	if n := r.usage.get(mcpserver.SurfaceApp); n != 3 {
		t.Errorf("app surface calls = %d, want 3", n)
	}
	if n := r.usage.get(mcpserver.SurfaceStudio); n != 0 {
		t.Errorf("studio surface calls = %d, want 0", n)
	}
	entries := r.audit.all()
	if len(entries) != 3 {
		t.Fatalf("audit entries = %d, want 3", len(entries))
	}
	want := mcpserver.AuditEntry{
		Sub: "u1", ClientID: "client-1", Tenant: testTenant, Tool: "task_list", ActingMode: "self",
		Surface: mcpserver.SurfaceApp, Model: "Task", Operation: "read", Result: mcpserver.ResultOK,
	}
	got := entries[0]
	got.Duration = 0
	if got != want {
		t.Errorf("audit = %+v, want %+v", got, want)
	}
	if entries[2].Result != mcpserver.ResultError || entries[2].Operation != "create" {
		t.Errorf("a refused create is audited as an error with its operation: %+v", entries[2])
	}
}

func TestAGatewayDenialIsAuditedAsDenied(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restStatus, r.gw.restBody = 403, `{"error":"not_exposed"}`
	call(t, r.connect(t, token(t, "u1", nil)), "task_list", nil)
	if e := r.audit.all(); len(e) != 1 || e[0].Result != mcpserver.ResultDenied {
		t.Fatalf("audit = %+v, want one denied", e)
	}
}

// manifestWithLimits is the test manifest with the project's own limits, as the gateway answers them.
func manifestWithLimits(limits string) string {
	return strings.Replace(testManifest, `"models":`, `"limits": `+limits+`, "models":`, 1)
}

func TestAProjectsOwnPerUserInFlightCapReplacesTheDefault(t *testing.T) {
	r := newRig(t, nil) // the deployment default is 2 in flight per user
	r.gw.manifest = manifestWithLimits(`{"per_user_in_flight": 1}`)
	tok := token(t, "u1", nil)
	cs := r.connect(t, tok)
	release, done := blocked(t, r, cs, tok, 1)
	defer func() { release(); done.Wait() }()
	if res := call(t, cs, "task_list", nil); !res.IsError || !strings.Contains(textOf(res), "this user") {
		t.Fatalf("second call = %v %q, want the project's cap of 1 to turn it away", res.IsError, textOf(res))
	}
}

func TestAProjectsOwnPerProjectInFlightCapReplacesTheDefault(t *testing.T) {
	r := newRig(t, nil) // the deployment default is 64 in flight per project
	r.gw.manifest = manifestWithLimits(`{"per_project_in_flight": 1}`)
	r.gw.verifyBody = `{"sub":"u2","email":"e","client_id":"c","scopes":["mcp:read"]}`
	other := r.connect(t, token(t, "u2", nil))
	r.gw.verifyBody = `{"sub":"u1","email":"e","client_id":"c","scopes":["mcp:read"]}`
	tok := token(t, "u1", nil)
	cs := r.connect(t, tok)
	release, done := blocked(t, r, cs, tok, 1)
	defer func() { release(); done.Wait() }()
	if res := call(t, other, "task_list", nil); !res.IsError || !strings.Contains(textOf(res), "project") {
		t.Fatalf("a second user = %v %q, want the project's cap of 1", res.IsError, textOf(res))
	}
}

func TestAProjectsOwnPerMinuteRateReplacesTheDefault(t *testing.T) {
	r := newRig(t, nil) // the deployment default is 60 a minute
	r.gw.manifest = manifestWithLimits(`{"per_user_per_minute": 2}`)
	cs := r.connect(t, token(t, "u1", nil))
	for i := range 2 {
		if res := call(t, cs, "task_list", nil); res.IsError {
			t.Fatalf("call %d inside the rate was refused: %s", i, textOf(res))
		}
	}
	if res := call(t, cs, "task_list", nil); !res.IsError || !strings.Contains(textOf(res), "more than 2 tool calls a minute") {
		t.Fatalf("third call = %v %q, want the project's rate of 2", res.IsError, textOf(res))
	}
}

func TestAProjectAboveTheCeilingIsHeldAtItAndLoggedOnce(t *testing.T) {
	logger, hook := logtest.NewNullLogger()
	r := newRig(t, func(d *Deps) {
		d.Ceilings = Limits{PerUserInFlight: 1, PerUserPerMinute: 100, PerProjectInFlight: 10}
		d.Log = logger
	})
	r.gw.manifest = manifestWithLimits(`{"per_user_in_flight": 50}`)
	tok := token(t, "u1", nil)
	cs := r.connect(t, tok)
	release, done := blocked(t, r, cs, tok, 1)
	defer func() { release(); done.Wait() }()
	for range 3 {
		if res := call(t, cs, "task_list", nil); !res.IsError {
			t.Fatal("a call over the ceiling of 1 was admitted")
		}
	}
	var clamped int
	for _, e := range hook.AllEntries() {
		if strings.Contains(e.Message, "ceiling") && strings.Contains(e.Message, "per_user_in_flight 50 held at 1") {
			clamped++
		}
	}
	if clamped != 1 {
		t.Fatalf("clamp log lines = %d, want 1 for the project", clamped)
	}
}

func TestLimitPolicyPicksAskedThenDefaultAndHoldsAtTheCeiling(t *testing.T) {
	defaults := Limits{PerUserInFlight: 2, PerUserPerMinute: 60, PerProjectInFlight: 64}
	ceilings := Limits{PerUserInFlight: 4, PerUserPerMinute: 300, PerProjectInFlight: 64}
	logger, hook := logtest.NewNullLogger()
	p := newLimitPolicy(defaults, ceilings, LineCaps{}, logger)
	cases := map[string]struct {
		ask  ManifestLimits
		want Limits
	}{
		"nothing asked":          {ManifestLimits{}, defaults},
		"asked within":           {ManifestLimits{PerUserInFlight: 3, PerUserPerMinute: 10, PerProjectInFlight: 5}, Limits{PerUserInFlight: 3, PerUserPerMinute: 10, PerProjectInFlight: 5}},
		"a bad value is ignored": {ManifestLimits{PerUserInFlight: -1, PerUserPerMinute: 0}, defaults},
		"asked above":            {ManifestLimits{PerUserInFlight: 9, PerUserPerMinute: 900, PerProjectInFlight: 65}, Limits{PerUserInFlight: 4, PerUserPerMinute: 300, PerProjectInFlight: 64}},
	}
	for name, c := range cases {
		if got := p.effective(mcpserver.Tenant("t-"+name), c.ask); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
	if n := len(hook.AllEntries()); n != 1 {
		t.Errorf("log lines = %d, want only the project that asked above its ceiling", n)
	}
	if got := newLimitPolicy(defaults, Limits{}, LineCaps{}, nil).effective(mcpserver.Tenant("t"), ManifestLimits{PerUserInFlight: 1000}); got.PerUserInFlight != 1000 {
		t.Errorf("with no ceiling a project's ask stands, got %+v", got)
	}
}

func TestLimitPolicyLogsAgainWhenTheAskChangesAndForgetsPastItsBound(t *testing.T) {
	logger, hook := logtest.NewNullLogger()
	p := newLimitPolicy(DefaultLimits(), Limits{PerUserInFlight: 1}, LineCaps{}, logger)
	p.effective(mcpserver.Tenant("t"), ManifestLimits{PerUserInFlight: 5})
	p.effective(mcpserver.Tenant("t"), ManifestLimits{PerUserInFlight: 5})
	p.effective(mcpserver.Tenant("t"), ManifestLimits{PerUserInFlight: 6})
	if n := len(hook.AllEntries()); n != 2 {
		t.Fatalf("log lines = %d, want 2 (one per distinct ask)", n)
	}
	for i := range clampLogLimit * 3 {
		p.effective(mcpserver.Tenant(fmt.Sprintf("tenant-%d", i)), ManifestLimits{PerUserInFlight: 5})
	}
	if len(p.logged) > clampLogLimit {
		t.Fatalf("remembered %d projects, memory must stay under %d", len(p.logged), clampLogLimit)
	}
}

func TestInFlightCountsLeaveNothingBehindOnceCallsFinish(t *testing.T) {
	f := newInFlight()
	var releases []func()
	for i := range 1000 {
		release, _, ok := f.acquire(fmt.Sprintf("k%d", i), 1)
		if !ok {
			t.Fatal("refused under the cap")
		}
		releases = append(releases, release)
	}
	if _, _, ok := f.acquire("k0", 1); ok {
		t.Fatal("admitted over the cap")
	}
	for _, release := range releases {
		release()
	}
	if len(f.n) != 0 {
		t.Fatalf("%d keys held after every call finished", len(f.n))
	}
}

func TestInFlightWithNoCapAdmitsEverythingAndKeepsNoCount(t *testing.T) {
	f := newInFlight()
	for range 100 {
		if _, _, ok := f.acquire("k", 0); !ok {
			t.Fatal("refused with no cap")
		}
	}
	if len(f.n) != 0 {
		t.Fatal("an uncapped key was counted")
	}
}
