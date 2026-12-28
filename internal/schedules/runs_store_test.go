package schedules

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules/spec"
)

type skippedRun struct {
	jobName string
	trigger string
	at      time.Time
	reason  string
}

type finishedRun struct {
	id         int64
	at         time.Time
	res        Result
	durationMs int64
}

type fakeRunStore struct {
	mu sync.Mutex

	startID  int64
	startErr error
	started  []string

	finishErr error
	finished  []finishedRun

	skippedErr error
	skipped    []skippedRun

	last    *LastResult
	lastErr error

	runs    []RunRecord
	runsErr error

	lastJob    string
	lastLimit  int
	lastBefore int64

	pruneErr   error
	pruneCalls []time.Time
	staleCalls []time.Time
}

func (f *fakeRunStore) StartRun(_ context.Context, jobName, trigger string, at time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return 0, f.startErr
	}
	f.started = append(f.started, jobName+":"+trigger)
	if f.startID != 0 {
		return f.startID, nil
	}
	return int64(len(f.started)), nil
}

func (f *fakeRunStore) FinishRun(_ context.Context, id int64, at time.Time, res Result, durationMs int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.finishErr != nil {
		return f.finishErr
	}
	f.finished = append(f.finished, finishedRun{id: id, at: at, res: res, durationMs: durationMs})
	return nil
}

func (f *fakeRunStore) RecordSkipped(_ context.Context, jobName, trigger string, at time.Time, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.skippedErr != nil {
		return f.skippedErr
	}
	f.skipped = append(f.skipped, skippedRun{jobName: jobName, trigger: trigger, at: at, reason: reason})
	return nil
}

func (f *fakeRunStore) LastRun(_ context.Context, jobName string) (*LastResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastErr != nil {
		return nil, f.lastErr
	}
	return f.last, nil
}

func (f *fakeRunStore) Runs(_ context.Context, jobName string, limit int, before int64) ([]RunRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastJob, f.lastLimit, f.lastBefore = jobName, limit, before
	if f.runsErr != nil {
		return nil, f.runsErr
	}
	return append([]RunRecord(nil), f.runs...), nil
}

func (f *fakeRunStore) PruneRuns(_ context.Context, before time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruneCalls = append(f.pruneCalls, before)
	return f.pruneErr
}

func (f *fakeRunStore) pruneCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pruneCalls)
}

func TestRunsEndpointAnswersEachWayItCanGo(t *testing.T) {
	svc := New(Deps{Off: "no database DSN to elect a leader in"})
	if code, body := serve(t, svc, http.MethodGet, "/poll/runs"); code != http.StatusServiceUnavailable || !strings.Contains(body, "not available") {
		t.Fatalf("GET /poll/runs without a store = %d %q", code, body)
	}

	rig := newRig(t, everyMinute)
	store := &fakeRunStore{runs: []RunRecord{{ID: 9, JobName: "poll", Trigger: TriggerTimer, Status: OutcomeOK}}}
	rig.svc.setRunStore(store)
	code, body := serve(t, rig.svc, http.MethodGet, "/poll/runs?limit=500&before=7")
	if code != http.StatusOK || !strings.Contains(body, `"runs"`) || !strings.Contains(body, `"jobName":"poll"`) {
		t.Fatalf("GET /poll/runs = %d %q", code, body)
	}
	if store.lastJob != "poll" || store.lastLimit != 200 || store.lastBefore != 7 {
		t.Errorf("store got job %q limit %d before %d, want poll/200/7", store.lastJob, store.lastLimit, store.lastBefore)
	}

	for _, target := range []string{"/poll/runs?limit=bad&before=-3", "/poll/runs?limit=0"} {
		code, _ = serve(t, rig.svc, http.MethodGet, target)
		if code != http.StatusOK || store.lastLimit != 50 || store.lastBefore != 0 {
			t.Errorf("GET %s = %d, store got limit %d before %d, want 200 and 50/0", target, code, store.lastLimit, store.lastBefore)
		}
	}

	store.runsErr = errors.New("database is away")
	if code, body = serve(t, rig.svc, http.MethodGet, "/poll/runs"); code != http.StatusInternalServerError || !strings.Contains(body, "could not read job run history") {
		t.Errorf("GET /poll/runs with a failing store = %d %q, want 500", code, body)
	}
}

func TestRunsClampsTheLimitAndRefusesWithoutAStore(t *testing.T) {
	svc := New(Deps{})
	if _, err := svc.Runs(context.Background(), "poll", 10, 0); !errors.Is(err, ErrHistoryOff) {
		t.Fatalf("Runs without a store = %v, want ErrHistoryOff", err)
	}
	for _, tc := range []struct{ in, want int }{{-1, 50}, {0, 50}, {12, 12}, {200, 200}, {201, 200}} {
		if got := boundedLimit(tc.in); got != tc.want {
			t.Errorf("boundedLimit(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
	store := &fakeRunStore{}
	svc.setRunStore(store)
	for _, tc := range []struct{ in, want int }{{0, 50}, {17, 17}, {500, 200}} {
		if _, err := svc.Runs(context.Background(), "poll", tc.in, 3); err != nil {
			t.Fatal(err)
		}
		if store.lastJob != "poll" || store.lastLimit != tc.want || store.lastBefore != 3 {
			t.Errorf("Runs limit %d passed job %q limit %d before %d, want poll/%d/3", tc.in, store.lastJob, store.lastLimit, store.lastBefore, tc.want)
		}
	}
}

func TestRetentionDaysPreferThePlanThenTheServerDefault(t *testing.T) {
	if got := New(Deps{}).retentionDays(); got != 30 {
		t.Errorf("default retention = %d, want 30", got)
	}
	if got := New(Deps{DefaultRetentionDays: 14}).retentionDays(); got != 14 {
		t.Errorf("server default retention = %d, want 14", got)
	}
	withPlan := New(Deps{
		DefaultRetentionDays: 14,
		Manifest: func() *proxy.RouteManifest {
			return &proxy.RouteManifest{Limits: &proxy.RouteLimits{JobRunRetentionDays: 7}}
		},
	})
	if got := withPlan.retentionDays(); got != 7 {
		t.Errorf("plan retention = %d, want 7", got)
	}
	withZeroPlan := New(Deps{
		DefaultRetentionDays: 14,
		Manifest: func() *proxy.RouteManifest {
			return &proxy.RouteManifest{Limits: &proxy.RouteLimits{}}
		},
	})
	if got := withZeroPlan.retentionDays(); got != 14 {
		t.Errorf("zero plan retention fell to %d, want the server default 14", got)
	}
}

func TestPruneRunsRunsAtMostOnceAMinute(t *testing.T) {
	now := at(t, "2026-12-12T10:00:00Z")
	svc := New(Deps{Manifest: func() *proxy.RouteManifest { return &proxy.RouteManifest{} }})
	store := &fakeRunStore{}
	svc.setRunStore(store)
	svc.pruneRuns(context.Background(), now)
	if store.pruneCount() != 1 || !store.pruneCalls[0].Equal(now.Add(-30*24*time.Hour)) {
		t.Fatalf("first prune = %v calls %v, want one at now minus 30 days", store.pruneCount(), store.pruneCalls)
	}
	svc.pruneRuns(context.Background(), now.Add(30*time.Second))
	if store.pruneCount() != 1 {
		t.Error("prune ran again within a minute")
	}
	store.pruneErr = errors.New("database is away")
	svc.pruneRuns(context.Background(), now.Add(2*time.Minute))
	if store.pruneCount() != 2 {
		t.Error("prune did not try again after a minute")
	}
	New(Deps{}).pruneRuns(context.Background(), now)
}

func TestListingPrefersStoredLastRunAndFallsBackToMemory(t *testing.T) {
	r := newRig(t, everyMinute)
	stored := &LastResult{Result: Result{Outcome: OutcomeRejected, Status: 403}, Trigger: TriggerTimer, At: at(t, "2026-12-12T09:59:00Z"), DurationMs: 18}
	store := &fakeRunStore{last: stored}
	r.svc.setRunStore(store)
	if got := jobByName(t, r.svc.Listing(), "poll").Last; got == nil || *got != *stored {
		t.Fatalf("listing last = %+v, want the stored result %+v", got, stored)
	}

	inMemory := LastResult{Result: Result{Outcome: OutcomeOK}, Trigger: TriggerManual, At: at(t, "2026-12-12T10:00:00Z")}
	r.svc.record("poll", inMemory)
	store.last = nil
	if got := jobByName(t, r.svc.Listing(), "poll").Last; got == nil || *got != inMemory {
		t.Fatalf("listing last with no stored row = %+v, want the in-memory result %+v", got, inMemory)
	}

	store.lastErr = errors.New("database is away")
	if got := jobByName(t, r.svc.Listing(), "poll").Last; got == nil || *got != inMemory {
		t.Fatalf("listing last with a failing store = %+v, want the in-memory result %+v", got, inMemory)
	}
}

func TestSkipRecordsTheSkippedRunAndToleratesStoreErrors(t *testing.T) {
	r := newRig(t, everyMinute)
	store := &fakeRunStore{}
	r.svc.setRunStore(store)
	res := r.svc.skip(context.Background(), "poll", TriggerManual)
	if res.Outcome != OutcomeSkipped || res.Trigger != TriggerManual || res.Reason == "" {
		t.Fatalf("skip result = %+v", res)
	}
	if len(store.skipped) != 1 || store.skipped[0].jobName != "poll" || store.skipped[0].trigger != TriggerManual || store.skipped[0].reason != res.Reason {
		t.Fatalf("stored skipped runs = %+v", store.skipped)
	}
	store.skippedErr = errors.New("database is away")
	if got := r.svc.skip(context.Background(), "poll", TriggerTimer); got.Outcome != OutcomeSkipped {
		t.Fatalf("skip with a failing store = %+v, want a skipped result", got)
	}
}

func TestRunStoresTheCycleAndToleratesStartAndFinishErrors(t *testing.T) {
	r := newRig(t, everyMinute)
	job, err := spec.Compile("poll", everyMinute["poll"])
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeRunStore{startID: 42}
	r.svc.setRunStore(store)
	due := at(t, "2026-12-12T10:01:00Z")
	if got := r.svc.run(context.Background(), job, due, TriggerManual); got.Outcome != OutcomeOK {
		t.Fatalf("run result = %+v", got)
	}
	if len(store.started) != 1 || store.started[0] != "poll:manual" {
		t.Fatalf("started = %v", store.started)
	}
	if len(store.finished) != 1 || store.finished[0].id != 42 || store.finished[0].res.Outcome != OutcomeOK {
		t.Fatalf("finished = %+v", store.finished)
	}

	store.startErr = errors.New("database is away")
	r.svc.setRunStore(store)
	if got := r.svc.run(context.Background(), job, due, TriggerTimer); got.Outcome != OutcomeOK {
		t.Fatalf("run with a failing StartRun = %+v", got)
	}
	if len(store.finished) != 1 {
		t.Error("FinishRun was called even though StartRun failed")
	}

	store.startErr = nil
	store.finishErr = errors.New("database is away")
	r.svc.setRunStore(store)
	if got := r.svc.run(context.Background(), job, due, TriggerTimer); got.Outcome != OutcomeOK {
		t.Fatalf("run with a failing FinishRun = %+v", got)
	}
}

func TestStepWaitsForTheRunHistoryStoreWhenADSNAndSet(t *testing.T) {
	r := newRig(t, everyMinute)
	svc := New(Deps{
		Manifest: func() *proxy.RouteManifest { return r.manifest },
		Leader:   r.leader,
		Invoker:  r.invoker,
		Now:      r.clock.Now,
		DSN:      "postgres://unused",
	})
	svc.Step(context.Background())
	if r.leader.timesAsked() != 0 || len(r.invoker.made()) != 0 {
		t.Fatalf("Step ran before the run store was open: asked %d, calls %d", r.leader.timesAsked(), len(r.invoker.made()))
	}
}

func TestOffReportsTheDepsReason(t *testing.T) {
	if got := New(Deps{}).Off(); got == "" {
		t.Error("New with no leader or invoker must say why jobs are off")
	}
	if got := New(Deps{Off: "one process answers for many projects", Leader: &fakeLeader{}, Invoker: &fakeInvoker{}}).Off(); got != "one process answers for many projects" {
		t.Errorf("Off() = %q", got)
	}
}

func scratchRunDSN(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	dsn := os.Getenv("SUPATYPE_TEST_DSN")
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + pool.Config().ConnConfig.Database
	return u.String()
}

func TestOpenRunsOpensTheStoreAndGivesUpAtShutdown(t *testing.T) {
	pool := scratchRunPool(t)
	dsn := scratchRunDSN(t, pool)
	svc := New(Deps{
		DSN:      dsn,
		Leader:   &fakeLeader{lease: &fakeLease{alive: true}},
		Invoker:  &fakeInvoker{result: Result{Outcome: OutcomeOK}},
		Manifest: func() *proxy.RouteManifest { return &proxy.RouteManifest{Schedules: everyMinute} },
	})
	if ok := svc.openRuns(context.Background()); !ok || svc.runStore() == nil {
		t.Fatalf("openRuns = %v, store %v, want an open store", ok, svc.runStore())
	}
	if st, ok := svc.runStore().(*PgRunStore); ok && st.pool != nil {
		t.Cleanup(st.pool.Close)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	bad := New(Deps{DSN: "postgres://nobody:x@127.0.0.1:1/none?connect_timeout=1"})
	if bad.openRuns(ctx) {
		t.Error("openRuns succeeded against an unreachable database")
	}

	runCtx, stopRun := context.WithCancel(context.Background())
	done := make(chan struct{})
	live := New(Deps{
		DSN:      dsn,
		Tick:     time.Hour,
		Leader:   &fakeLeader{lease: &fakeLease{alive: true}},
		Invoker:  &fakeInvoker{result: Result{Outcome: OutcomeOK}},
		Now:      time.Now,
		Manifest: func() *proxy.RouteManifest { return &proxy.RouteManifest{Schedules: everyMinute} },
	})
	go func() {
		live.Run(runCtx)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && live.runStore() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	stopRun()
	<-done
	if live.runStore() == nil {
		t.Error("Run did not open the run history store from the DSN")
	}
	if st, ok := live.runStore().(*PgRunStore); ok && st.pool != nil {
		st.pool.Close()
	}
}

func (f *fakeRunStore) CloseStale(_ context.Context, startedBefore, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.staleCalls = append(f.staleCalls, startedBefore)
	return nil
}
