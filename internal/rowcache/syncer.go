package rowcache

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// DefaultEvery is how often a running server checks, with no prompting, that the database still
// carries the registrations its schema declares. It is what heals a database restored from a backup
// or recreated under a running server with no restart.
const DefaultEvery = 5 * time.Minute

// ErrNotReady means the server does not yet know what to reconcile against: a managed gateway whose
// merged manifest has not installed holds only the file manifest, which may declare nothing, and
// reconciling against it would unregister everything.
var ErrNotReady = errors.New("the route manifest has not been merged yet")

// Backoff paces the attempts at one pass while the database is not accepting connections yet, which
// is the ordinary state for the first seconds of a boot.
type Backoff struct {
	First, Max time.Duration
	// Attempts is how many times one prompt tries before leaving it to the next prompt or tick.
	Attempts int
}

// DefaultBackoff is what a running server uses: about two minutes of trying across the first boot.
var DefaultBackoff = Backoff{First: time.Second, Max: 30 * time.Second, Attempts: 8}

// SyncerConfig says what to keep registered, and where.
type SyncerConfig struct {
	// DB is the project's Postgres. Nil, or a nil result, is "no database", which a pass reports as
	// ErrUnavailable.
	DB func() DB
	// Schema is the REST schema registrations are made in.
	Schema func() string
	// Tables is the declared set: the tables whose schema says `rows: true`, read when the pass runs
	// so it is always the live manifest's.
	Tables func() []string
	// Ready reports whether the declared set can be trusted yet. Nil means always. A pass made before it
	// says so does nothing and answers ErrNotReady.
	Ready func() bool
	// Every is the interval of the periodic pass. Zero means DefaultEvery.
	Every time.Duration
	// Retry paces a failing pass. The zero value means DefaultBackoff.
	Retry Backoff
}

// Syncer keeps the database's row-cache registrations in step with the declared set.
//
// Whoever brings a database up reconciles it, so nothing depends on somebody sending a request. It runs
// when a manifest goes live, on the first boot, when asked, and every few minutes. Passes never overlap:
// two concurrent ones would issue duplicate registrations.
type Syncer struct {
	cfg  SyncerConfig
	wake chan struct{}

	mu        sync.Mutex
	lastSkips string
}

// NewSyncer makes a syncer. It does nothing until Run.
func NewSyncer(cfg SyncerConfig) *Syncer {
	if cfg.Every <= 0 {
		cfg.Every = DefaultEvery
	}
	if cfg.Retry == (Backoff{}) {
		cfg.Retry = DefaultBackoff
	}
	return &Syncer{cfg: cfg, wake: make(chan struct{}, 1)}
}

// Trigger asks for a pass soon. It never blocks, and a burst of triggers is one pass: the pass reads the
// declared set when it runs, so it is always the newest.
func (s *Syncer) Trigger() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run is the loop: a pass on every trigger and on every tick, until ctx is done. It runs on its own
// goroutine, so a slow or absent database never holds up serving.
func (s *Syncer) Run(ctx context.Context) {
	tick := time.NewTicker(s.cfg.Every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-tick.C:
		}
		s.passWithRetry(ctx)
	}
}

// passWithRetry runs a pass, and again after a wait while it fails for a reason that may pass. A
// database with no row cache is not such a reason and is not retried.
func (s *Syncer) passWithRetry(ctx context.Context) {
	wait := s.cfg.Retry.First
	for attempt := 1; ; attempt++ {
		_, err := s.Pass(ctx)
		if err == nil || errors.Is(err, ErrUnavailable) || errors.Is(err, ErrNotReady) || ctx.Err() != nil {
			return
		}
		if attempt >= s.cfg.Retry.Attempts {
			logrus.WithError(err).Warn("rowcache: giving up for now, the next manifest change or periodic check tries again")
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, s.cfg.Retry.Max)
	}
}

// Pass makes one reconcile of the declared set, and reports what it did. One at a time: a pass waits for
// the one in progress, and reads the declared set once its turn comes, so it never acts on an older one.
func (s *Syncer) Pass(ctx context.Context) (Outcome, error) {
	return s.PassAfter(ctx, func() error { return nil })
}

// PassAfter is Pass with prepare run first, in the same turn. An explicit request for a reconcile
// installs the manifest in prepare. The install also prompts a pass of its own, and that one now waits,
// so the caller is told what changed and not that nothing was left to do.
func (s *Syncer) PassAfter(ctx context.Context, prepare func() error) (Outcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := prepare(); err != nil {
		return Outcome{}, err
	}
	return s.passLocked(ctx, s.cfg.Schema(), s.cfg.Tables())
}

// PassWith is Pass for a declared set and schema the caller names, which the admin API does when it
// saves a change. It takes the same turn as every other pass, so two never run at once.
func (s *Syncer) PassWith(ctx context.Context, schema string, tables []string) (Outcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.passLocked(ctx, schema, tables)
}

func (s *Syncer) passLocked(ctx context.Context, schema string, tables []string) (Outcome, error) {
	if s.cfg.Ready != nil && !s.cfg.Ready() {
		logrus.Debug("rowcache: waiting for the merged manifest, nothing reconciled")
		return Outcome{}, ErrNotReady
	}
	var db DB
	if s.cfg.DB != nil {
		db = s.cfg.DB()
	}
	out, err := Reconcile(ctx, db, schema, tables)
	s.report(out, err)
	return out, err
}

// report logs a pass at the level its outcome deserves. A skipped table is the one thing here a user can
// act on, so it is a warning, said once for as long as the same tables are skipped.
func (s *Syncer) report(out Outcome, err error) {
	switch {
	case errors.Is(err, ErrUnavailable):
		logrus.Debug("rowcache: no row cache on this database, nothing to register")
		return
	case err != nil:
		logrus.WithError(err).Warn("rowcache: reconcile failed")
		return
	}
	if len(out.Registered) > 0 {
		logrus.WithField("tables", out.Registered).Info("rowcache: registered")
	}
	if len(out.Unregistered) > 0 {
		logrus.WithField("tables", out.Unregistered).Info("rowcache: unregistered")
	}
	s.reportSkips(out.Skipped)
}

func (s *Syncer) reportSkips(skips []Skip) {
	lines := make([]string, 0, len(skips))
	for _, sk := range skips {
		lines = append(lines, sk.Table+": "+sk.Reason)
	}
	sort.Strings(lines)
	joined := strings.Join(lines, "\n")
	if joined == s.lastSkips {
		return
	}
	s.lastSkips = joined
	for _, sk := range skips {
		logrus.WithField("table", sk.Table).Warn("rowcache: not registered: " + sk.Reason)
	}
}
