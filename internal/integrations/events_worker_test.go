package integrations

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/erasure"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
	eventsync "github.com/supatype/server/internal/integrations/sync"
)

// fakeWorker answers RunOnce with the next of its batch sizes.
type fakeWorker struct {
	batches  []int
	runs     atomic.Int32
	purges   atomic.Int32
	runErr   error
	purgeN   int64
	purgeErr error
	done     time.Duration
	dead     time.Duration
}

func (f *fakeWorker) RunOnce(context.Context) (int, error) {
	i := int(f.runs.Add(1)) - 1
	if f.runErr != nil {
		return 0, f.runErr
	}
	if i < len(f.batches) {
		return f.batches[i], nil
	}
	return 0, nil
}

func (f *fakeWorker) Purge(_ context.Context, done, dead time.Duration) (int64, bool, error) {
	f.purges.Add(1)
	f.done, f.dead = done, dead
	return f.purgeN, true, f.purgeErr
}

func workerService(t *testing.T, w *fakeWorker) (*Service, *logtest.Hook) {
	t.Helper()
	s := newTestService(t, Deps{EventRetention: time.Hour, FailedEventRetention: 2 * time.Hour})
	logger, hook := logtest.NewNullLogger()
	s.log = logrus.NewEntry(logger)
	s.worker = w
	s.setState(Ready, "")
	return s, hook
}

func TestTheEventTickDrainsABacklogBeforeWaiting(t *testing.T) {
	full := eventsync.DefaultBatch
	w := &fakeWorker{batches: []int{full, full, 3}}
	s, _ := workerService(t, w)
	s.eventTick(context.Background())
	if w.runs.Load() != 3 {
		t.Errorf("passes = %d, want 3: full batches mean more are waiting", w.runs.Load())
	}
}

func TestTheEventTickStopsWhenTheContextEnds(t *testing.T) {
	w := &fakeWorker{batches: []int{eventsync.DefaultBatch, eventsync.DefaultBatch}}
	s, _ := workerService(t, w)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.eventTick(ctx)
	if w.runs.Load() != 1 {
		t.Errorf("passes = %d", w.runs.Load())
	}
}

func TestTheEventTickDoesNothingWhileTheFeatureIsNotReady(t *testing.T) {
	w := &fakeWorker{}
	s, _ := workerService(t, w)
	s.setState(Unavailable, "no schema")
	s.eventTick(context.Background())
	s.purgeTick(context.Background())
	if w.runs.Load() != 0 || w.purges.Load() != 0 {
		t.Error("the worker ran while the feature was off")
	}
}

func TestAWorkerFailureIsLoggedAsAFactAndAShutdownIsNot(t *testing.T) {
	w := &fakeWorker{runErr: errors.New("db down"), purgeErr: errors.New("db down")}
	s, hook := workerService(t, w)
	s.eventTick(context.Background())
	s.purgeTick(context.Background())
	if n := len(hook.AllEntries()); n != 2 {
		t.Errorf("log lines = %d", n)
	}
	hook.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.eventTick(ctx)
	s.purgeTick(ctx)
	if n := len(hook.AllEntries()); n != 0 {
		t.Errorf("a shutdown was logged as a failure: %d lines", n)
	}
}

func TestThePurgeTickUsesTheConfiguredRetention(t *testing.T) {
	w := &fakeWorker{purgeN: 4}
	s, hook := workerService(t, w)
	s.purgeTick(context.Background())
	if w.done != time.Hour || w.dead != 2*time.Hour {
		t.Errorf("retention = %v %v", w.done, w.dead)
	}
	if len(hook.AllEntries()) != 1 {
		t.Error("a purge that deleted events is logged")
	}
}

func TestTheEventLoopTicksUntilTheContextEnds(t *testing.T) {
	w := &fakeWorker{}
	s, _ := workerService(t, w)
	s.deps.EventEvery, s.deps.PurgeEvery = time.Millisecond, time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() { s.eventLoop(ctx); close(finished) }()
	deadline := time.After(5 * time.Second)
	for w.runs.Load() == 0 || w.purges.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("the loop never ticked")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case <-finished:
	case <-deadline:
		t.Fatal("the loop did not stop")
	}
}

func TestRunStartsTheEventLoopBesideTheRenewalLoopAndStopsBoth(t *testing.T) {
	w := &fakeWorker{}
	s, _ := workerService(t, w)
	s.deps.EventEvery, s.deps.RenewEvery = time.Millisecond, time.Millisecond
	s.attempt = func(context.Context) bool { return false }
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	s.Run(ctx)
	if w.runs.Load() == 0 {
		t.Error("Run did not drive the event worker")
	}
}

func TestTheReplayRouteNeedsTheKeyAndAnOpenStore(t *testing.T) {
	s := newTestService(t, Deps{})
	s.setState(Ready, "")
	if code, body, _ := call(t, s, http.MethodPost, "/integrations/v1/events/replay", false); code != http.StatusUnauthorized || body.Code != "service_role_required" {
		t.Errorf("without the key = %d %+v", code, body)
	}
	if code, body, _ := call(t, s, http.MethodPost, "/integrations/v1/events/replay", true); code != http.StatusServiceUnavailable || body.Code != "integrations_unavailable" {
		t.Errorf("without a store = %d %+v", code, body)
	}
	s.store = &store.Store{}
	if code, body, _ := call(t, s, http.MethodPost, "/integrations/v1/events/replay", true); code != http.StatusBadRequest || body.Code != "invalid_request" {
		t.Errorf("with a store = %d %+v", code, body)
	}
}

func TestTheWorkerIsBuiltOverTheOpenStoreAndAsksForAFreshEraser(t *testing.T) {
	s := newTestService(t, Deps{})
	if s.buildWorker(&store.Store{}, nil) == nil {
		t.Fatal("no worker")
	}
	err := lazyEraser{s}.HandleTopic(context.Background(), "acme", spec.ErasureRule{EraseTenant: true}, "t", nil)
	if !errors.Is(err, erasure.ErrUnavailable) {
		t.Errorf("before the database is open the eraser must say so: %v", err)
	}
}
