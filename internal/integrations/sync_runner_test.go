package integrations

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/connections"
)

// fakeSyncer counts passes and answers with a canned result.
type fakeSyncer struct {
	ticks atomic.Int32
	err   error
}

func (f *fakeSyncer) Tick(context.Context) (bool, error) {
	f.ticks.Add(1)
	return true, f.err
}

func syncService(t *testing.T, w *fakeSyncer) (*Service, *logtest.Hook) {
	t.Helper()
	s := newTestService(t, Deps{})
	logger, hook := logtest.NewNullLogger()
	s.log = logrus.NewEntry(logger)
	s.syncer = w
	s.setState(Ready, "")
	return s, hook
}

func TestTheSyncTickRunsOnePassWhenReady(t *testing.T) {
	w := &fakeSyncer{}
	s, _ := syncService(t, w)
	s.syncTick(context.Background())
	if w.ticks.Load() != 1 {
		t.Errorf("passes = %d, want 1", w.ticks.Load())
	}
}

func TestTheSyncTickDoesNothingWhileTheFeatureIsNotReady(t *testing.T) {
	w := &fakeSyncer{}
	s, _ := syncService(t, w)
	s.setState(Unavailable, "no schema")
	s.syncTick(context.Background())
	s.syncer = nil
	s.setState(Ready, "")
	s.syncTick(context.Background())
	if w.ticks.Load() != 0 {
		t.Error("the runner ran while the feature was off")
	}
}

func TestAFailedSyncPassIsLoggedUnlessTheServerIsStopping(t *testing.T) {
	w := &fakeSyncer{err: errors.New("database down")}
	s, hook := syncService(t, w)
	s.syncTick(context.Background())
	if len(hook.AllEntries()) != 1 || hook.LastEntry().Level != logrus.ErrorLevel {
		t.Errorf("entries = %v", hook.AllEntries())
	}
	hook.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.syncTick(ctx)
	if len(hook.AllEntries()) != 0 {
		t.Errorf("a failure while stopping is not an error: %v", hook.AllEntries())
	}
}

func TestTheSyncLoopTicksUntilTheContextEnds(t *testing.T) {
	w := &fakeSyncer{}
	s, _ := syncService(t, w)
	s.deps.SyncEvery = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.syncLoop(ctx); close(done) }()
	deadline := time.After(5 * time.Second)
	for w.ticks.Load() < 2 {
		select {
		case <-deadline:
			t.Fatal("the loop never ticked twice")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	<-done
}

func TestTheDefaultSyncPeriodIsAMinute(t *testing.T) {
	if got := New(Deps{}).deps.SyncEvery; got != time.Minute {
		t.Errorf("SyncEvery = %v", got)
	}
}

func TestWakingTheSyncLoopRunsAPassWithoutWaitingForTheTicker(t *testing.T) {
	w := &fakeSyncer{}
	s, _ := syncService(t, w)
	s.deps.SyncEvery = time.Hour
	// Two calls before the loop looks are one look, and neither waits for it.
	s.wakeSync()
	s.wakeSync()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.syncLoop(ctx); close(done) }()
	deadline := time.After(5 * time.Second)
	for w.ticks.Load() < 1 {
		select {
		case <-deadline:
			t.Fatal("the loop was never woken")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	<-done
	if w.ticks.Load() != 1 {
		t.Errorf("passes = %d, want 1", w.ticks.Load())
	}
}

// movedCatchUps records whether a catch-up was brought forward.
type movedCatchUps struct {
	connections.CatchUpStore
	err error
}

func (m movedCatchUps) CatchUpNow(context.Context, string, string) error { return m.err }

func TestACatchUpAskedForWakesTheLoopOnlyOnceItIsDue(t *testing.T) {
	woken := 0
	wake := func() { woken++ }
	failed := errors.New("database down")
	if err := (promptCatchUps{movedCatchUps{err: failed}, wake}).CatchUpNow(context.Background(), "stripe", ""); !errors.Is(err, failed) || woken != 0 {
		t.Errorf("err = %v, woken = %d", err, woken)
	}
	if err := (promptCatchUps{movedCatchUps{}, wake}).CatchUpNow(context.Background(), "stripe", ""); err != nil || woken != 1 {
		t.Errorf("err = %v, woken = %d", err, woken)
	}
}
