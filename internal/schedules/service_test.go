package schedules

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules/spec"
)

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// clock is a moved-by-hand clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fakeLease struct {
	mu       sync.Mutex
	alive    bool
	released int
}

func (l *fakeLease) Alive(context.Context) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.alive
}

func (l *fakeLease) Release(context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.released++
}

func (l *fakeLease) setAlive(v bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.alive = v
}

func (l *fakeLease) releases() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.released
}

type fakeLeader struct {
	mu    sync.Mutex
	lease Lease
	err   error
	asked int
}

func (l *fakeLeader) TryAcquire(context.Context) (Lease, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked++
	return l.lease, l.err
}

func (l *fakeLeader) set(lease Lease, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lease, l.err = lease, err
}

func (l *fakeLeader) timesAsked() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.asked
}

type call struct {
	name string
	due  time.Time
}

type fakeInvoker struct {
	mu     sync.Mutex
	calls  []call
	result Result
	// block holds each call until it is closed or the context ends.
	block chan struct{}
	// during runs inside each call, to move the clock.
	during func()
}

func (f *fakeInvoker) Invoke(ctx context.Context, job *spec.Job, due time.Time) Result {
	f.mu.Lock()
	f.calls = append(f.calls, call{job.Name, due})
	result, block, during := f.result, f.block, f.during
	f.mu.Unlock()
	if during != nil {
		during()
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
		}
	}
	return result
}

func (f *fakeInvoker) made() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

// waitForCalls waits for n calls to have started: a run is a goroutine, so Step returns before it.
func (f *fakeInvoker) waitForCalls(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(f.made()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d calls started, want %d", len(f.made()), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// names are the called jobs' names, sorted: runs started by one Step are goroutines, so their order is not.
func names(calls []call) []string {
	out := make([]string, len(calls))
	for i, c := range calls {
		out[i] = c.name
	}
	sort.Strings(out)
	return out
}

// rig is a service on a moved-by-hand clock with a leader that always grants the lease, and the logs
// it wrote.
type rig struct {
	svc      *Service
	clock    *clock
	lease    *fakeLease
	leader   *fakeLeader
	invoker  *fakeInvoker
	logs     *logtest.Hook
	manifest *proxy.RouteManifest
}

func newRig(t *testing.T, jobs map[string]spec.Schedule) *rig {
	t.Helper()
	r := &rig{
		clock:    &clock{t: at(t, "2026-12-12T10:00:30Z")},
		lease:    &fakeLease{alive: true},
		invoker:  &fakeInvoker{result: Result{Outcome: OutcomeOK}},
		manifest: &proxy.RouteManifest{Schedules: jobs},
	}
	r.leader = &fakeLeader{lease: r.lease}
	r.svc = New(Deps{
		Manifest: func() *proxy.RouteManifest { return r.manifest },
		Leader:   r.leader,
		Invoker:  r.invoker,
		Now:      r.clock.Now,
	})
	logger, hook := logtest.NewNullLogger()
	r.svc.log = logger.WithField("component", "schedules")
	r.logs = hook
	return r
}

// step runs one pass and waits for the runs it started.
func (r *rig) step() {
	r.svc.Step(context.Background())
	r.svc.wg.Wait()
}

func (r *rig) logged(level logrus.Level, contains string) []*logrus.Entry {
	var out []*logrus.Entry
	for _, e := range r.logs.AllEntries() {
		if e.Level == level && strings.Contains(e.Message, contains) {
			out = append(out, e)
		}
	}
	return out
}

var everyMinute = map[string]spec.Schedule{"poll": {Function: "poll-stock", Every: 60}}

func TestADueJobIsCalledOnceWhenItComesDue(t *testing.T) {
	r := newRig(t, everyMinute)
	r.step() // 10:00:30, the leadership is taken and the next run is 10:01:00
	if got := r.invoker.made(); len(got) != 0 {
		t.Fatalf("a job that is not due was called: %+v", got)
	}
	r.clock.Advance(30 * time.Second) // 10:01:00
	r.step()
	r.step() // the same moment again must not call it again
	r.clock.Advance(time.Minute)
	r.step()
	got := r.invoker.made()
	if len(got) != 2 || !got[0].due.Equal(at(t, "2026-12-12T10:01:00Z")) || !got[1].due.Equal(at(t, "2026-12-12T10:02:00Z")) {
		t.Errorf("calls = %+v, want runs due at 10:01:00 and 10:02:00", got)
	}
}

// A run missed because a tick was late, or nothing was leading, is not made up.
func TestARunMissedWhileTheClockWasAsleepIsNotMadeUp(t *testing.T) {
	r := newRig(t, everyMinute)
	r.step()
	r.clock.Advance(30 * time.Minute)
	r.step()
	got := r.invoker.made()
	if len(got) != 1 || !got[0].due.Equal(at(t, "2026-12-12T10:01:00Z")) {
		t.Fatalf("thirty missed runs became %+v, want one", got)
	}
	r.step() // 10:30:30: next is 10:31:00
	if len(r.invoker.made()) != 1 {
		t.Error("the missed runs were made up on the next tick")
	}
}

func TestAJobIsSkippedWhileItsPreviousRunIsStillGoing(t *testing.T) {
	r := newRig(t, everyMinute)
	r.invoker.block = make(chan struct{})
	r.step()
	r.clock.Advance(30 * time.Second)
	r.svc.Step(context.Background()) // 10:01:00 starts a run that does not finish
	r.clock.Advance(time.Minute)
	r.svc.Step(context.Background()) // 10:02:00 is due, and the first run is still going
	r.invoker.waitForCalls(t, 1)
	if got := r.invoker.made(); len(got) != 1 {
		t.Fatalf("a second run started over the first: %+v", got)
	}
	if skipped := r.logged(logrus.WarnLevel, "run skipped"); len(skipped) != 1 || skipped[0].Data["schedule"] != "poll" {
		t.Errorf("the skip was not logged with the job's name: %+v", skipped)
	}
	close(r.invoker.block)
	r.svc.wg.Wait()
	r.clock.Advance(time.Minute)
	r.step() // 10:03:00: free again
	if got := r.invoker.made(); len(got) != 2 {
		t.Errorf("the job did not run again once it was free: %+v", got)
	}
}

func TestAReplicaThatIsNotTheLeaderCallsNothing(t *testing.T) {
	r := newRig(t, everyMinute)
	r.leader.set(nil, nil)
	r.step()
	r.clock.Advance(time.Hour)
	r.step()
	if got := r.invoker.made(); len(got) != 0 {
		t.Errorf("a standby called %+v", got)
	}
	if r.leader.timesAsked() != 2 {
		t.Errorf("a standby asked for the leadership %d times, want once a tick", r.leader.timesAsked())
	}
}

func TestAFailureToAskForTheLeadershipIsLoggedOnceAndRetried(t *testing.T) {
	r := newRig(t, everyMinute)
	r.leader.set(nil, errors.New("connection refused"))
	r.step()
	r.step()
	if got := r.logged(logrus.ErrorLevel, "connection refused"); len(got) != 1 {
		t.Errorf("the same failure was logged %d times, want once", len(got))
	}
	r.leader.set(r.lease, nil)
	r.step()
	if r.leader.timesAsked() != 3 {
		t.Errorf("asked %d times, want it to keep asking", r.leader.timesAsked())
	}
}

// A new leader starts its clock from its own now: what the last leader missed is not run.
func TestLosingTheLeadershipDropsTheClockAndTheNextLeaderDoesNotCatchUp(t *testing.T) {
	r := newRig(t, everyMinute)
	r.step() // leading, next run 10:01:00
	r.lease.setAlive(false)
	r.leader.set(nil, nil)
	r.clock.Advance(5 * time.Minute) // 10:05:30: the lease is gone, and nobody leads
	r.step()
	if r.lease.releases() != 1 {
		t.Errorf("the lost lease was released %d times, want once", r.lease.releases())
	}
	if len(r.logged(logrus.WarnLevel, "lost the leadership")) != 1 {
		t.Error("losing the leadership was not logged")
	}
	second := &fakeLease{alive: true}
	r.leader.set(second, nil)
	r.step() // leads again at 10:05:30: next is 10:06:00, not the 10:01:00 it missed
	if got := r.invoker.made(); len(got) != 0 {
		t.Fatalf("the new leader made up runs: %+v", got)
	}
	r.clock.Advance(30 * time.Second)
	r.step()
	if got := r.invoker.made(); len(got) != 1 || !got[0].due.Equal(at(t, "2026-12-12T10:06:00Z")) {
		t.Errorf("calls = %+v, want one run due at 10:06:00", got)
	}
}

func TestTheManifestIsFollowedOnEveryTick(t *testing.T) {
	r := newRig(t, everyMinute)
	r.step() // next run of poll: 10:01:00
	// poll is changed to every 2 minutes (next 10:02:00), and another job is added.
	r.manifest.Schedules = map[string]spec.Schedule{
		"poll":  {Function: "poll-stock", Every: 120},
		"other": {Function: "other-fn", Every: 60},
	}
	r.clock.Advance(30 * time.Second) // 10:01:00
	r.step()
	if got := r.invoker.made(); len(got) != 0 {
		t.Fatalf("a changed job ran on its old schedule, or a new one ran at once: %+v", got)
	}
	r.clock.Advance(time.Minute) // 10:02:00: both are due
	r.step()
	if got := names(r.invoker.made()); !slices.Equal(got, []string{"other", "poll"}) {
		t.Fatalf("calls = %v, want other and poll", got)
	}
	// A job removed from the manifest stops.
	r.manifest.Schedules = map[string]spec.Schedule{"other": {Function: "other-fn", Every: 60}}
	r.clock.Advance(time.Minute) // 10:03:00
	r.step()
	if got := r.invoker.made(); len(got) != 3 || got[2].name != "other" {
		t.Errorf("a removed job ran, or an unchanged one did not: %+v", got)
	}
}

func TestSchedulesAreCompiledAgainOnlyWhenTheyChange(t *testing.T) {
	r := newRig(t, map[string]spec.Schedule{"poll": {Function: "poll-stock", Every: 60}})
	first, _ := r.svc.compiledJobs()
	again, _ := r.svc.compiledJobs()
	if len(first) != 1 || first[0] != again[0] {
		t.Fatal("an unchanged manifest was compiled again")
	}
	// Edited in place, the same map and the same pointer: still seen as a change.
	r.manifest.Schedules["poll"] = spec.Schedule{Function: "poll-stock", Every: 120}
	changed, _ := r.svc.compiledJobs()
	if changed[0] == first[0] || changed[0].Schedule.Every != 120 {
		t.Errorf("an edited schedule was not compiled again: %+v", changed[0].Schedule)
	}
}

func TestAJobThatIsUnchangedKeepsItsNextRunAcrossTicks(t *testing.T) {
	r := newRig(t, map[string]spec.Schedule{"nightly": {Function: "report", Cron: "0 3 * * *"}})
	r.step()
	r.clock.Advance(16 * time.Hour) // 02:00:30 the next day
	r.step()
	r.clock.Advance(time.Hour) // 03:00:30
	r.step()
	if got := r.invoker.made(); len(got) != 1 || !got[0].due.Equal(at(t, "2026-12-13T03:00:00Z")) {
		t.Errorf("calls = %+v, want one run due at 03:00", got)
	}
}

func TestAnInvalidEntryIsLeftOutAndReportedOnceWhileTheOthersRun(t *testing.T) {
	r := newRig(t, map[string]spec.Schedule{
		"poll": {Function: "poll-stock", Every: 60},
		"bad":  {Function: "x"},
	})
	r.step()
	r.step()
	if got := r.logged(logrus.ErrorLevel, "schedules left out"); len(got) != 1 {
		t.Errorf("the bad entry was reported %d times, want once", len(got))
	}
	r.clock.Advance(30 * time.Second)
	r.step()
	if got := r.invoker.made(); len(got) != 1 || got[0].name != "poll" {
		t.Errorf("calls = %+v, want only poll", got)
	}
}

func TestAScheduleThatNeverComesDueIsSaidSoAndNeverRuns(t *testing.T) {
	r := newRig(t, map[string]spec.Schedule{"feb": {Function: "f", Cron: "0 0 30 2 *"}})
	r.step()
	r.clock.Advance(24 * time.Hour)
	r.step()
	if got := r.invoker.made(); len(got) != 0 {
		t.Errorf("an impossible schedule ran: %+v", got)
	}
	if got := r.logged(logrus.WarnLevel, "never comes due"); len(got) != 1 || got[0].Data["schedule"] != "feb" {
		t.Errorf("the schedule was not reported once with its name: %+v", got)
	}
}

func TestAMissingManifestHasNoJobs(t *testing.T) {
	r := newRig(t, everyMinute)
	r.svc.deps.Manifest = func() *proxy.RouteManifest { return nil }
	r.step()
	r.clock.Advance(time.Hour)
	r.step()
	if got := r.invoker.made(); len(got) != 0 {
		t.Errorf("no manifest, yet %+v ran", got)
	}
}

// What a run logs: its name, its outcome and how long it took, and the reason or status when it did
// not complete. Nothing it sent or received.
func TestEachRunLogsItsNameOutcomeAndDuration(t *testing.T) {
	for _, c := range []struct {
		result Result
		level  logrus.Level
		field  string
		want   any
	}{
		{Result{Outcome: OutcomeOK}, logrus.InfoLevel, "", nil},
		{Result{Outcome: OutcomeRejected, Status: 422}, logrus.WarnLevel, "status", 422},
		{Result{Outcome: OutcomeUnavailable, Reason: "function answered 502"}, logrus.WarnLevel, "reason", "function answered 502"},
	} {
		r := newRig(t, everyMinute)
		r.invoker.result = c.result
		r.invoker.during = func() { r.clock.Advance(250 * time.Millisecond) }
		r.step()
		r.clock.Advance(30 * time.Second)
		r.step()
		var ran []*logrus.Entry
		for _, e := range r.logs.AllEntries() {
			if e.Data["outcome"] != nil {
				ran = append(ran, e)
			}
		}
		if len(ran) != 1 {
			t.Fatalf("%+v: %d run entries, want one", c.result, len(ran))
		}
		e := ran[0]
		if e.Level != c.level || e.Data["schedule"] != "poll" || e.Data["function"] != "poll-stock" ||
			e.Data["outcome"] != c.result.Outcome || e.Data["duration_ms"] != int64(250) {
			t.Errorf("%+v: logged %v %v", c.result, e.Level, e.Data)
		}
		if c.field != "" && e.Data[c.field] != c.want {
			t.Errorf("%+v: %s = %v, want %v", c.result, c.field, e.Data[c.field], c.want)
		}
		if c.field == "" && (e.Data["status"] != nil || e.Data["reason"] != nil) {
			t.Errorf("a run that completed logged %v", e.Data)
		}
	}
}

func TestNewFillsInWhatIsLeftOut(t *testing.T) {
	s := New(Deps{})
	if s.deps.Off == "" || s.deps.Tick != DefaultTick || s.deps.Now == nil || s.deps.Manifest() != nil {
		t.Errorf("an empty Deps gave %+v", s.deps)
	}
	on := New(Deps{Leader: &fakeLeader{}, Invoker: &fakeInvoker{}})
	if on.deps.Off != "" {
		t.Errorf("a service with a leader and an invoker is off: %q", on.deps.Off)
	}
	if got := New(Deps{Leader: &fakeLeader{}, Invoker: &fakeInvoker{}, Tick: time.Second}).deps.Tick; got != time.Second {
		t.Errorf("Tick = %v, want the one given", got)
	}
}

func TestAServiceThatIsOffSaysWhyAndWaitsForShutdown(t *testing.T) {
	s := New(Deps{Off: "per-tenant manifests"})
	logger, hook := logtest.NewNullLogger()
	s.log = logger.WithField("component", "schedules")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("an off service returned before shutdown")
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("an off service did not return at shutdown")
	}
	if e := hook.LastEntry(); e == nil || !strings.Contains(e.Message, "timed jobs are off: per-tenant manifests") {
		t.Errorf("last log = %+v", e)
	}
}

// stepClock moves a minute every time it is read, so every tick of Run finds a job due.
type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Minute)
	return c.t
}

func TestRunKeepsTheClockAndGivesTheLeadershipBackAtShutdown(t *testing.T) {
	lease := &fakeLease{alive: true}
	invoker := &fakeInvoker{result: Result{Outcome: OutcomeOK}, block: make(chan struct{})}
	s := New(Deps{
		Manifest: func() *proxy.RouteManifest { return &proxy.RouteManifest{Schedules: everyMinute} },
		Leader:   &fakeLeader{lease: lease},
		Invoker:  invoker,
		Now:      (&stepClock{t: at(t, "2026-12-12T10:00:00Z")}).Now,
		Tick:     5 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(invoker.made()) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if len(invoker.made()) == 0 {
		t.Fatal("Run never called a due job")
	}
	cancel() // the run in flight is blocked until its context ends
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after shutdown")
	}
	if lease.releases() != 1 {
		t.Errorf("the leadership was given back %d times, want once", lease.releases())
	}
}

func TestRunWithoutTheLeadershipReturnsAtShutdown(t *testing.T) {
	s := New(Deps{Leader: &fakeLeader{}, Invoker: &fakeInvoker{}, Tick: 5 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after shutdown")
	}
}
