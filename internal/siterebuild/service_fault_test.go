package siterebuild

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
)

func visibleTxn() []changelog.FoldTxn {
	return []changelog.FoldTxn{{CommitLSN: "0/40", Tables: posts(1)}}
}

func TestAFoldOfAVisibleAtTableAsksTheLeaderToReadTheNextVisibleAtAgain(t *testing.T) {
	r := newFaultRig(t, visibleManifest(), dueRow())
	if err := r.svc.Fold(ctx, visibleTxn()); err != nil || !r.svc.visibleDirty.Load() {
		t.Errorf("fold %v, dirty %v", err, r.svc.visibleDirty.Load())
	}
	plain := newFaultRig(t, githubManifest(), dueRow())
	if err := plain.svc.Fold(ctx, visibleTxn()); err != nil || plain.svc.visibleDirty.Load() {
		t.Errorf("a table with no visibleAt must not ask: fold %v, dirty %v", err, plain.svc.visibleDirty.Load())
	}
	if !plain.db.saw("set folded_through_lsn") {
		t.Error("the fold position must move past the batch")
	}
}

func TestAFoldThatCannotBeStoredSaysSoAndKeepsTheCause(t *testing.T) {
	r := newFaultRig(t, githubManifest(), rule{match: "set folded_through_lsn", err: errBoom}, dueRow())
	err := r.svc.Fold(ctx, visibleTxn())
	if !errors.Is(err, errBoom) || !strings.Contains(err.Error(), "site rebuilds: fold") {
		t.Errorf("want a wrapped error, got %v", err)
	}
	if r.svc.visibleDirty.Load() {
		t.Error("a fold that failed counted nothing")
	}
}

func TestADeploymentThatCannotBeRecordedIsLoggedAndAnUnknownOneIsNot(t *testing.T) {
	r := newFaultRig(t, githubManifest(), rule{match: "set status = 'deployed'", err: errBoom}, foundRow(StatusSent))
	r.svc.MarkDeployed(ctx, knownID, "v1")
	if !r.warned("could not record that a rebuild's deployment is live") {
		t.Error("a store failure must be said")
	}
	quiet := newFaultRig(t, githubManifest(), foundRow(StatusPending))
	quiet.svc.MarkDeployed(ctx, knownID, "v1")
	if quiet.warned("deployment is live") {
		t.Error("a row never sent is left alone without a warning")
	}
}

// lease counts how often it is asked and released.
type lease struct {
	mu       sync.Mutex
	alive    bool
	released int
}

func (l *lease) Alive(context.Context) bool { return l.alive }
func (l *lease) Release(context.Context)    { l.mu.Lock(); l.released++; l.mu.Unlock() }

type leaderOf struct {
	lease *lease
	err   error
	asked int
}

func (l *leaderOf) TryAcquire(context.Context) (schedules.Lease, error) {
	l.asked++
	if l.err != nil {
		return nil, l.err
	}
	if l.lease == nil {
		return nil, nil
	}
	return l.lease, nil
}

func TestTheLeaderKeepsALiveLeaseAndTakesANewOneWhenItIsLost(t *testing.T) {
	r := newFaultRig(t, githubManifest())
	lost := &lease{}
	fresh := &lease{alive: true}
	leader := &leaderOf{lease: fresh}
	r.svc.deps.Leader, r.svc.lease = leader, lost
	r.svc.lastVisible = faultNow
	if !r.svc.lead(ctx) || r.svc.lease != schedules.Lease(fresh) || !r.svc.lastVisible.IsZero() {
		t.Errorf("a lost lease must be replaced and the visibleAt read again: lease %v", r.svc.lease)
	}
	if !r.svc.lead(ctx) || leader.asked != 1 {
		t.Errorf("a live lease is kept without asking again, asked %d times", leader.asked)
	}
}

func TestWithoutALeaseTheLeaderDoesNothing(t *testing.T) {
	for name, leader := range map[string]schedules.Leader{"none": nil, "refused": &leaderOf{}, "failing": &leaderOf{err: errBoom}} {
		r := newFaultRig(t, githubManifest(), dueRow())
		r.svc.deps.Leader = leader
		r.svc.Step(ctx)
		if len(r.sender.sent()) != 0 || r.svc.lease != nil {
			t.Errorf("%s: a replica that is not the leader must not send", name)
		}
		if name == "failing" && !r.warned("could not elect the rebuild sender") {
			t.Error("an election that failed must be said")
		}
	}
}

func TestRunStepsUntilItsContextEndsThenGivesTheLeadershipBack(t *testing.T) {
	r := newFaultRig(t, githubManifest())
	held := &lease{alive: true}
	r.svc.deps.Leader, r.svc.deps.Tick = &leaderOf{lease: held}, time.Millisecond
	stopped := make(chan struct{})
	runCtx, cancel := context.WithCancel(ctx)
	go func() { r.svc.Run(runCtx); close(stopped) }()
	waitFor(t, func() bool { return r.db.saw("set status = 'no_deploy'") })
	cancel()
	<-stopped
	if held.released != 1 || r.svc.lease != nil {
		t.Errorf("the lease was released %d times", held.released)
	}
	r.svc.stop()
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out waiting")
}

func offUntilCancelled(t *testing.T, s *Service) string {
	t.Helper()
	runCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() { s.Run(runCtx); close(stopped) }()
	waitFor(t, func() bool { _, why := s.ready(); return why != startingReason })
	cancel()
	<-stopped
	_, why := s.ready()
	return why
}

func TestRunStaysOffWhereTheFeatureCannotWork(t *testing.T) {
	cases := map[string]Deps{
		"per-tenant manifests": {PerTenant: true, DSN: "postgres://x"},
		"no database DSN":      {},
	}
	for want, deps := range cases {
		s := New(deps)
		if got := offUntilCancelled(t, s); !strings.Contains(got, want) || s.Ready() {
			t.Errorf("%s: reason %q, ready %v", want, got, s.Ready())
		}
	}
}

func TestRunSaysWhyItCannotOpenTheTablesAndKeepsTheServerUp(t *testing.T) {
	s := New(Deps{DSN: "postgres://user@127.0.0.1:1/none?connect_timeout=1"})
	if got := offUntilCancelled(t, s); !strings.HasPrefix(got, "cannot open the tables: ") || s.Ready() {
		t.Errorf("reason %q, ready %v", got, s.Ready())
	}
	if err := s.prepare(ctx); err == nil {
		t.Error("a database that cannot be reached must fail prepare")
	}
}

func TestPgLeaderRefusesADSNItCannotReadAndOpensOneItCan(t *testing.T) {
	if _, err := pgLeader("postgres://user@host:notaport/db"); err == nil {
		t.Error("an unreadable DSN must be refused up front")
	}
	leader, err := pgLeader("postgres://user@127.0.0.1:1/none")
	if err != nil || leader == nil {
		t.Errorf("opening a leader does not connect: %v %v", leader, err)
	}
}

func TestPrepareOpensTheTablesOfARealDatabaseAndElectsALeader(t *testing.T) {
	_, dsn := scratchPool(t)
	s := New(Deps{DSN: dsn, Manifest: func() *proxy.RouteManifest { return githubManifest() }})
	if err := s.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	if !s.Ready() || s.deps.Leader == nil {
		t.Errorf("ready %v, leader %v", s.Ready(), s.deps.Leader)
	}
	if err := s.Fold(ctx, visibleTxn()); err != nil {
		t.Errorf("a service that opened its own tables folds: %v", err)
	}
}
