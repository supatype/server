package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// fakeCatchUps records what was scheduled, over the same rows the runner claims.
type fakeCatchUps struct {
	*fakePhases
	saved     []string
	restarted []string
	ensured   []string
	saveErr   error
	state     json.RawMessage
	stateErr  error
	err       error
}

func (f *fakeCatchUps) SaveSyncProgress(_ context.Context, _ store.SyncKey, cursor string) error {
	f.saved = append(f.saved, cursor)
	return f.saveErr
}
func (f *fakeCatchUps) EnsureCatchUp(_ context.Context, integration string) error {
	f.ensured = append(f.ensured, integration)
	return f.err
}
func (f *fakeCatchUps) RestartCatchUp(_ context.Context, integration, tenant string) error {
	f.restarted = append(f.restarted, integration+"|"+tenant)
	return f.err
}

func (f *fakeCatchUps) SetupState(context.Context, string, string) (json.RawMessage, error) {
	return f.state, f.stateErr
}

type catchUpRig struct {
	r     *Runner
	st    *fakeCatchUps
	hooks *fakeHooks
	set   *spec.Set
	row   *phaseRow
}

// newCatchUpRig is a runner with one catch-up due, whose hook answers each call from answers.
func newCatchUpRig(t *testing.T, cursor string, answers ...any) *catchUpRig {
	t.Helper()
	g := &catchUpRig{st: &fakeCatchUps{fakePhases: newFakePhases()}, hooks: &fakeHooks{}}
	g.set = &spec.Set{Integrations: map[string]spec.Integration{
		"acme": {Name: "acme", Connection: &spec.Connection{
			Obtain: spec.ObtainPasted, CatchUp: &spec.CatchUp{Handler: "acme-catch-up", EverySeconds: 7200},
		}},
		"plain": {Name: "plain"},
	}}
	g.hooks.reply = func(string) (HookAnswer, error) {
		next := answers[min(len(g.hooks.calls), len(answers))-1]
		if err, ok := next.(error); ok {
			return HookAnswer{}, err
		}
		return HookAnswer{Rows: []byte(next.(string))}, nil
	}
	g.row = g.st.add(store.PhaseCatchUp, "", "", cursor)
	g.r = NewRunner(RunnerConfig{
		Store: g.st, Phases: g.st, CatchUps: g.st, Hooks: g.hooks, Set: func() *spec.Set { return g.set }, Now: g.st.clock,
	})
	return g
}

func (g *catchUpRig) tick(t *testing.T) {
	t.Helper()
	if _, err := g.r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestACatchUpAsksPageAfterPageAndKeepsWhereItEnded(t *testing.T) {
	g := newCatchUpRig(t, "", `{"cursor":"p2"}`, `{"cursor":"p3"}`, `{"cursor":"since:1","done":true}`)
	g.tick(t)
	var asked []string
	for _, c := range g.hooks.calls {
		if c.function != "acme-catch-up" || c.payload["integration"] != "acme" {
			t.Errorf("call = %+v", c)
		}
		asked = append(asked, c.payload["cursor"].(string))
	}
	if !reflect.DeepEqual(asked, []string{"", "p2", "p3"}) || !reflect.DeepEqual(g.st.saved, []string{"p2", "p3"}) {
		t.Errorf("asked %q, saved %q", asked, g.st.saved)
	}
	if g.row.status != store.SyncDue || g.row.Cursor != "since:1" || !g.row.due.Equal(g.st.now.Add(2*time.Hour)) {
		t.Errorf("row = %+v", g.row)
	}
	g.st.advance(2 * time.Hour)
	g.hooks.calls = nil
	g.hooks.reply = func(string) (HookAnswer, error) {
		return HookAnswer{Rows: []byte(`{"cursor":"since:1","done":true}`)}, nil
	}
	g.tick(t)
	if len(g.hooks.calls) != 1 || g.hooks.calls[0].payload["cursor"] != "since:1" {
		t.Errorf("the next run asked %+v", g.hooks.calls)
	}
}

func TestACatchUpHearsWhatTheProjectListensToAndWhatSetupKept(t *testing.T) {
	g := newCatchUpRig(t, "", `{"done":true}`)
	acme := g.set.Integrations["acme"]
	acme.Events = &spec.Events{Handlers: map[string]string{"paid": "a", "late": "b"}}
	g.set.Integrations["acme"] = acme
	g.st.state = json.RawMessage(`{"address":"we_1"}`)
	g.tick(t)
	got := g.hooks.calls[0].payload
	if !reflect.DeepEqual(got["events"], []any{"late", "paid"}) || !reflect.DeepEqual(got["state"], map[string]any{"address": "we_1"}) {
		t.Errorf("payload = %v", got)
	}
}

func TestACatchUpWaitsWhenWhatSetupKeptCannotBeRead(t *testing.T) {
	g := newCatchUpRig(t, "p1", `{"done":true}`)
	g.st.stateErr = errors.New("database is down")
	g.tick(t)
	if len(g.hooks.calls) != 0 || g.row.Cursor != "p1" || g.row.status != store.SyncDue {
		t.Errorf("calls = %v, row = %+v", g.hooks.calls, g.row)
	}
}

func TestACatchUpThatFailsIsTriedAgainAndNeverStopsForGood(t *testing.T) {
	for name, tc := range map[string]struct {
		answer any
		reason string
		wait   time.Duration
	}{
		"said no with a reason": {&HookRefusal{Status: 409, Message: "The key was deleted."}, "The key was deleted.", 2 * time.Hour},
		"said no":               {&HookRefusal{Function: "f", Status: 400}, "the hook rejected the event: hook f answered 400", 2 * time.Hour},
		"unreadable":            {`[`, errCatchUpAnswer.Error(), 2 * time.Hour},
		"going nowhere":         {`{"cursor":"here"}`, errCursorStuck.Error(), 2 * time.Hour},
		"no answer":             {errors.New("hook f did not answer"), "hook f did not answer", delayFor(1, nil)},
	} {
		t.Run(name, func(t *testing.T) {
			g := newCatchUpRig(t, "here", tc.answer)
			g.tick(t)
			if g.row.status != store.SyncDue || g.row.reason != tc.reason || g.row.due.Sub(g.st.now) > tc.wait*2 || g.row.due.Sub(g.st.now) < tc.wait/2 {
				t.Errorf("row = %+v, due in %s", g.row, g.row.due.Sub(g.st.now))
			}
		})
	}
	g := newCatchUpRig(t, "", errors.New("down"))
	g.row.Attempts = maxCopyAttempts - 1
	g.tick(t)
	if g.row.status != store.SyncDue || g.row.Attempts != 0 || !g.row.due.Equal(g.st.now.Add(2*time.Hour)) {
		t.Errorf("after too many failures: %+v", g.row)
	}
}

func TestACatchUpStopsWhenItsPlaceCannotBeSavedOrItIsGone(t *testing.T) {
	g := newCatchUpRig(t, "", `{"cursor":"p2"}`)
	g.st.saveErr = errors.New("disk")
	g.tick(t)
	if len(g.hooks.calls) != 1 || g.row.reason != "disk" {
		t.Errorf("calls %d, row %+v", len(g.hooks.calls), g.row)
	}
	gone := newCatchUpRig(t, "", `{}`)
	gone.set = &spec.Set{}
	gone.tick(t)
	if len(gone.hooks.calls) != 0 || gone.row.reason != errNoCatchUp.Error() || !gone.row.due.Equal(gone.st.now.Add(DefaultChangesEvery)) {
		t.Errorf("row = %+v", gone.row)
	}
	none := newCatchUpRig(t, "", `{}`)
	none.r.cfg.Hooks = nil
	none.tick(t)
	if none.row.reason != errNoHooks.Error() {
		t.Errorf("row = %+v", none.row)
	}
}

func TestACatchUpWhoseKeyWasReplacedOrRemovedStopsAndChangesNothing(t *testing.T) {
	g := newCatchUpRig(t, "p1", `{"cursor":"p2"}`, `{"cursor":"p3","done":true}`)
	g.st.saveErr = fmt.Errorf("wrapped: %w", store.ErrNotRunning)
	due := g.row.due
	g.tick(t)
	if len(g.hooks.calls) != 1 || g.row.reason != "" || g.row.Cursor != "p1" || !g.row.due.Equal(due) {
		t.Errorf("calls %d, row %+v", len(g.hooks.calls), g.row)
	}
}

func TestConnectingStartsACatchUpAndAPushGivesOneToAConnectionWithout(t *testing.T) {
	g := newCatchUpRig(t, "", `{"done":true}`)
	g.r.OnNewTenant(context.Background(), "acme", "")
	g.r.OnNewTenant(context.Background(), "plain", "")
	g.tick(t)
	if !reflect.DeepEqual(g.st.restarted, []string{"acme|"}) || !reflect.DeepEqual(g.st.ensured, []string{"acme"}) {
		t.Errorf("restarted %q, ensured %q", g.st.restarted, g.st.ensured)
	}
	// A failure to schedule is logged and stops neither the save nor the pass.
	g.st.err = errors.New("disk")
	g.r.OnNewTenant(context.Background(), "acme", "")
	g.tick(t)
	g.r.cfg.CatchUps = nil
	g.r.OnNewTenant(context.Background(), "acme", "")
	g.tick(t)
}
