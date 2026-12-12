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

type countingRenewer struct {
	calls atomic.Int32
	err   error
}

func (c *countingRenewer) RenewDue(context.Context) (connections.RenewReport, error) {
	c.calls.Add(1)
	return connections.RenewReport{}, c.err
}

func TestARenewalTickDoesNothingWhileTheFeatureIsOff(t *testing.T) {
	s := newTestService(t, Deps{})
	r := &countingRenewer{}
	s.renewer = r
	s.renewTick(context.Background()) // Starting
	s.setState(Unavailable, "no schema")
	s.renewTick(context.Background())
	s.setState(Ready, "")
	s.renewer = nil
	s.renewTick(context.Background()) // no manager yet
	if r.calls.Load() != 0 {
		t.Fatalf("renewal ran %d times while the feature was not serving", r.calls.Load())
	}
}

func TestARenewalTickRunsOnceWhenReady(t *testing.T) {
	s := newTestService(t, Deps{})
	r := &countingRenewer{}
	s.renewer = r
	s.setState(Ready, "")
	s.renewTick(context.Background())
	if r.calls.Load() != 1 {
		t.Fatalf("calls = %d", r.calls.Load())
	}
}

func TestAFailedRenewalPassIsLoggedAndTheNextTickStillRuns(t *testing.T) {
	s := newTestService(t, Deps{})
	logger, hook := logtest.NewNullLogger()
	s.log = logrus.NewEntry(logger)
	r := &countingRenewer{err: errors.New("listing failed")}
	s.renewer = r
	s.setState(Ready, "")
	s.renewTick(context.Background())
	s.renewTick(context.Background())
	if r.calls.Load() != 2 || len(hook.AllEntries()) != 2 {
		t.Fatalf("calls = %d log entries = %d", r.calls.Load(), len(hook.AllEntries()))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.renewTick(ctx)
	if len(hook.AllEntries()) != 2 {
		t.Error("a pass cut short by shutdown was logged as a failure")
	}
}

func TestTheRenewalTickerRunsUntilTheContextEnds(t *testing.T) {
	s := newTestService(t, Deps{RenewEvery: 5 * time.Millisecond})
	r := &countingRenewer{}
	s.renewer = r
	s.setState(Ready, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.renewLoop(ctx); close(done) }()
	deadline := time.After(5 * time.Second)
	for r.calls.Load() < 2 {
		select {
		case <-deadline:
			t.Fatal("the ticker did not run twice")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the ticker did not stop")
	}
}

func TestRunKeepsTheTickerGoingWhenTheFeatureStaysOff(t *testing.T) {
	s := newTestService(t, Deps{RenewEvery: 5 * time.Millisecond})
	s.attempt = func(context.Context) bool { return false }
	r := &countingRenewer{}
	s.renewer = r
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	if r.calls.Load() != 0 {
		t.Errorf("renewal ran %d times with the feature off", r.calls.Load())
	}
}

func TestTheRenewalIntervalDefaultsToAMinute(t *testing.T) {
	if got := New(Deps{}).deps.RenewEvery; got != time.Minute {
		t.Errorf("RenewEvery = %v", got)
	}
}

// storeStub satisfies connections.Store for a manager that is built but never asked for anything.
type storeStub struct{ connections.Store }

func TestTheManagerIsBuiltWithTheConfiguredCipherOrOneWithEncryptionOff(t *testing.T) {
	s := newTestService(t, Deps{})
	if m := s.buildManager(storeStub{}); m == nil {
		t.Fatal("no manager without a cipher")
	}
	cipher, err := connections.NewCipher("", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	s2 := newTestService(t, Deps{Cipher: cipher})
	if m := s2.buildManager(storeStub{}); m == nil {
		t.Fatal("no manager with a cipher")
	}
	if s.Connections() != nil {
		t.Error("the manager is exposed before the feature is ready")
	}
	built := s.buildManager(storeStub{})
	s.mu.Lock()
	s.manager = built
	s.mu.Unlock()
	if s.Connections() != built {
		t.Error("Connections does not return the manager")
	}
}
