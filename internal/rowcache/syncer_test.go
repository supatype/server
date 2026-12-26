package rowcache

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// syncDB is a fakeDB that is safe to share between the syncer's goroutine and the test, and can fail the
// way a database that is not up yet fails.
type syncDB struct {
	mu   sync.Mutex
	db   *fakeDB
	fail func(attempt int) error
	// inFlight and overlapped catch two passes running at once.
	inFlight, overlapped atomic.Int32
	slow                 time.Duration
	wanted               atomic.Int32
}

func newSyncDB(schema string, registered ...string) *syncDB {
	return &syncDB{db: newDB(schema, registered...)}
}

func (s *syncDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if which(sql) == "wanted" {
		attempt := int(s.wanted.Add(1))
		if n := s.inFlight.Add(1); n > 1 {
			s.overlapped.Add(1)
		}
		defer s.inFlight.Add(-1)
		time.Sleep(s.slow)
		if s.fail != nil {
			if err := s.fail(attempt); err != nil {
				return nil, err
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Query(ctx, sql, args...)
}

func (s *syncDB) registeredNow() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.did("register")
}

func (s *syncDB) drop(qualified string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.db.registered, qualified)
}

func (s *syncDB) has(qualified string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.registered[qualified]
}

func syncerFor(db DB, tables ...string) *Syncer {
	return NewSyncer(SyncerConfig{
		DB:     func() DB { return db },
		Schema: func() string { return "public" },
		Tables: func() []string { return tables },
		Every:  time.Hour,
		Retry:  Backoff{First: time.Millisecond, Max: 5 * time.Millisecond, Attempts: 5},
	})
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func runSyncer(t *testing.T, s *Syncer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func TestAPassRegistersTheDeclaredSet(t *testing.T) {
	db := newSyncDB("public")
	out, err := syncerFor(db, "company", "job_post").Pass(context.Background())
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if want := []string{"company", "job_post"}; !reflect.DeepEqual(sorted(out.Registered), want) {
		t.Errorf("registered = %v, want %v", out.Registered, want)
	}
}

func sorted(in []string) []string {
	out := append([]string(nil), in...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func TestASecondPassRegistersAndUnregistersNothing(t *testing.T) {
	db := newSyncDB("public")
	s := syncerFor(db, "company")
	if _, err := s.Pass(context.Background()); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	out, err := s.Pass(context.Background())
	if err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if out.Changed() {
		t.Errorf("a converged pass did work: %+v", out)
	}
	if got := db.registeredNow(); len(got) != 1 {
		t.Errorf("register was called %d times, want once", len(got))
	}
}

func TestATriggerRunsAPassWithoutWaitingForIt(t *testing.T) {
	db := newSyncDB("public")
	db.slow = 200 * time.Millisecond
	s := syncerFor(db, "company")
	start := time.Now()
	s.Trigger()
	s.Trigger()
	if took := time.Since(start); took > 50*time.Millisecond {
		t.Fatalf("Trigger blocked for %v", took)
	}
	runSyncer(t, s)
	eventually(t, "the triggered pass to register company", func() bool { return db.has("public.company") })
}

func TestADatabaseThatIsNotUpYetIsRetriedUntilItIs(t *testing.T) {
	db := newSyncDB("public")
	down := errors.New("connection refused")
	db.fail = func(attempt int) error {
		if attempt <= 3 {
			return down
		}
		return nil
	}
	s := syncerFor(db, "company")
	s.Trigger()
	runSyncer(t, s)
	eventually(t, "company to be registered once the database answers", func() bool { return db.has("public.company") })
	if got := db.wanted.Load(); got != 4 {
		t.Errorf("the database was asked %d times, want 4 (three refusals and the success)", got)
	}
}

func TestAPassThatKeepsFailingGivesUpUntilTheNextPrompt(t *testing.T) {
	db := newSyncDB("public")
	db.fail = func(int) error { return errors.New("connection refused") }
	s := syncerFor(db, "company")
	s.Trigger()
	runSyncer(t, s)
	eventually(t, "the attempts to be used up", func() bool { return db.wanted.Load() >= 5 })
	time.Sleep(50 * time.Millisecond)
	if got := db.wanted.Load(); got != 5 {
		t.Errorf("tried %d times, want it to stop at the 5 attempts allowed", got)
	}
}

func TestNoRowCacheOnTheDatabaseIsNotRetried(t *testing.T) {
	db := newSyncDB("public")
	db.fail = func(int) error { return pgErr("42P01") }
	hook := logtest.NewGlobal()
	defer hook.Reset()
	prev := logrus.GetLevel()
	logrus.SetLevel(logrus.DebugLevel)
	defer logrus.SetLevel(prev)

	s := syncerFor(db, "company")
	s.Trigger()
	runSyncer(t, s)
	eventually(t, "the first pass", func() bool { return db.wanted.Load() >= 1 })
	time.Sleep(60 * time.Millisecond)
	if got := db.wanted.Load(); got != 1 {
		t.Errorf("an unavailable row cache was tried %d times, want once", got)
	}
	for _, e := range hook.AllEntries() {
		if e.Level <= logrus.WarnLevel {
			t.Errorf("an absent row cache logged at %s: %s", e.Level, e.Message)
		}
	}
}

func TestATableWithNoPrimaryKeyIsLoggedOnceAndDoesNotFailThePass(t *testing.T) {
	db := newSyncDB("public")
	db.db.noPK["audit_log"] = true
	hook := logtest.NewGlobal()
	defer hook.Reset()

	s := syncerFor(db, "company", "audit_log")
	for range 3 {
		out, err := s.Pass(context.Background())
		if err != nil {
			t.Fatalf("a table with no primary key failed the pass: %v", err)
		}
		if len(out.Skipped) != 1 || out.Skipped[0].Table != "audit_log" {
			t.Fatalf("skipped = %+v, want audit_log", out.Skipped)
		}
	}
	warnings := 0
	for _, e := range hook.AllEntries() {
		if e.Level == logrus.WarnLevel && e.Data["table"] == "audit_log" {
			warnings++
		}
	}
	if warnings != 1 {
		t.Errorf("audit_log was warned about %d times over three passes, want once", warnings)
	}
	if !db.has("public.company") {
		t.Error("the table with a key was not registered")
	}
}

func TestPassesNeverOverlap(t *testing.T) {
	db := newSyncDB("public")
	db.slow = 30 * time.Millisecond
	s := syncerFor(db, "company")
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Pass(context.Background()); err != nil {
				t.Errorf("Pass: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := db.overlapped.Load(); got != 0 {
		t.Errorf("%d passes ran while another was in progress", got)
	}
	if got := db.registeredNow(); len(got) != 1 {
		t.Errorf("register was called %d times across six passes, want once", len(got))
	}
}

func TestThePeriodicPassHealsARestoredDatabase(t *testing.T) {
	db := newSyncDB("public")
	s := NewSyncer(SyncerConfig{
		DB:     func() DB { return db },
		Schema: func() string { return "public" },
		Tables: func() []string { return []string{"company"} },
		Every:  20 * time.Millisecond,
		Retry:  Backoff{First: time.Millisecond, Max: time.Millisecond, Attempts: 2},
	})
	runSyncer(t, s)
	eventually(t, "the first registration", func() bool { return db.has("public.company") })
	db.drop("public.company")
	eventually(t, "the registration to come back with no prompt", func() bool { return db.has("public.company") })
}

func TestAPassWithNoDatabaseIsUnavailable(t *testing.T) {
	s := NewSyncer(SyncerConfig{
		Schema: func() string { return "public" },
		Tables: func() []string { return []string{"company"} },
	})
	if _, err := s.Pass(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

// The admin API's own reconcile takes the same turn as the lifecycle's.
func TestAPassForANamedSetNeverOverlapsAnother(t *testing.T) {
	db := newSyncDB("public")
	db.slow = 30 * time.Millisecond
	s := syncerFor(db, "company")
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if i%2 == 0 {
				_, err = s.Pass(context.Background())
			} else {
				_, err = s.PassWith(context.Background(), "public", []string{"company"})
			}
			if err != nil {
				t.Errorf("pass: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := db.overlapped.Load(); got != 0 {
		t.Errorf("%d passes ran while another was in progress", got)
	}
}

func TestNothingIsReconciledUntilTheSyncerIsReady(t *testing.T) {
	db := newSyncDB("public", "company")
	var ready atomic.Bool
	s := NewSyncer(SyncerConfig{
		DB:     func() DB { return db },
		Schema: func() string { return "public" },
		Tables: func() []string { return nil },
		Ready:  ready.Load,
	})
	if _, err := s.Pass(context.Background()); !errors.Is(err, ErrNotReady) {
		t.Fatalf("err = %v, want ErrNotReady", err)
	}
	if got := db.wanted.Load(); got != 0 || !db.has("public.company") {
		t.Errorf("a pass that was not ready touched the database (asked %d times, company registered: %v)", got, db.has("public.company"))
	}
	ready.Store(true)
	out, err := s.Pass(context.Background())
	if err != nil || len(out.Unregistered) != 1 {
		t.Errorf("a ready pass: %+v, %v; want company unregistered", out, err)
	}
}

// A shutdown that comes while a failed pass waits to retry ends the wait at once: the retry loop
// does not hold the server's drain for the rest of its backoff.
func TestAStopDuringTheRetryWaitEndsItAtOnce(t *testing.T) {
	db := newSyncDB("public")
	db.fail = func(int) error { return errors.New("connection refused") }
	s := syncerFor(db, "company")
	s.cfg.Retry = Backoff{First: time.Hour, Max: time.Hour, Attempts: 5}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.passWithRetry(ctx)
		close(done)
	}()
	eventually(t, "the first attempt to fail", func() bool { return db.wanted.Load() == 1 })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the retry wait did not end when the context was cancelled")
	}
	if got := db.wanted.Load(); got != 1 {
		t.Errorf("tried %d times after the stop, want only the first attempt", got)
	}
}
