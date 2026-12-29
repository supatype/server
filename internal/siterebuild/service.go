package siterebuild

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/uuid"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/pgdial"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
)

// LeaderLock names the advisory lock that makes one replica the sender.
const LeaderLock = "supatype.siterebuild.leader"

// DefaultTick is how often the leader looks at the pending row.
const DefaultTick = time.Second

// retryPrepareEvery is how long to wait before trying to open the tables again.
const retryPrepareEvery = 10 * time.Second

// startingReason is the reason a service gives before its first attempt to open the tables.
const startingReason = "starting"

// ErrNotReady is what a fold says while the tables are not open yet. The change-log slot holds
// where it is and tries again.
var ErrNotReady = errors.New("site rebuilds: the tables are not open yet")

// Deps is everything the service needs from the gateway.
type Deps struct {
	// Manifest returns the manifest being served right now, read on every use so a push is followed.
	Manifest func() *proxy.RouteManifest
	// DSN is the server's SQL login. Empty leaves the feature off.
	DSN string
	// PerTenant is true when one process answers for many projects, where one leader cannot follow
	// many databases.
	PerTenant bool
	// Sender makes one attempt: outbound.Direct, or outbound.ControlPlane on Cloud.
	Sender outbound.Sender
	// Project and Environment name this deployment in the request body.
	Project, Environment string
	// Leader elects the sending replica. Nil means a Postgres advisory lock on DSN.
	Leader schedules.Leader
	// Now is the clock. Nil means time.Now; tests move it.
	Now func() time.Time
	// Tick is how often the leader acts. Zero means DefaultTick.
	Tick time.Duration
}

// Service is the content rebuild feature of one server process.
type Service struct {
	deps Deps
	log  *logrus.Entry

	mu     sync.Mutex
	store  *Store
	reason string

	// Used by the one goroutine running Step.
	lease       schedules.Lease
	nextVisible *time.Time
	lastVisible time.Time

	// visibleDirty asks the leader to read the next visibleAt again, after a fold touched a table
	// that has one.
	visibleDirty atomic.Bool
}

// New builds the service. It does nothing until Run, and its routes answer 503 until the tables open.
func New(deps Deps) *Service {
	if deps.Manifest == nil {
		deps.Manifest = func() *proxy.RouteManifest { return nil }
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Tick <= 0 {
		deps.Tick = DefaultTick
	}
	return &Service{deps: deps, log: logrus.WithField("component", "site_rebuilds"), reason: startingReason}
}

func (s *Service) now() time.Time { return s.deps.Now() }

// Attach gives the service its store, for a caller that opened the tables itself.
func (s *Service) Attach(st *Store) {
	s.mu.Lock()
	s.store, s.reason = st, ""
	s.mu.Unlock()
}

// ready is the store, or nil with the reason the feature is off.
func (s *Service) ready() (*Store, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store, s.reason
}

func (s *Service) off(reason string) {
	s.mu.Lock()
	s.reason = reason
	s.mu.Unlock()
}

func (s *Service) manifest() *proxy.RouteManifest {
	if m := s.deps.Manifest(); m != nil {
		return m
	}
	return &proxy.RouteManifest{Schema: "public"}
}

// schema is where the model tables live.
func (s *Service) schema() string {
	if schema := s.manifest().Schema; schema != "" {
		return schema
	}
	return "public"
}

// Fold is the change-log listener's callback: it counts a batch into the pending row.
func (s *Service) Fold(ctx context.Context, txns []changelog.FoldTxn) error {
	st, why := s.ready()
	if st == nil {
		return s.foldWithoutStore(why)
	}
	watched := s.manifest().SiteRebuild
	touched, err := st.Fold(ctx, txns, watched, s.now())
	if err != nil {
		return wrap("fold", err)
	}
	for _, table := range touched {
		if watched[table].VisibleAt != "" {
			s.visibleDirty.Store(true)
		}
	}
	return nil
}

// foldWithoutStore answers a fold that arrives while the tables are not open. While the service is
// still starting the slot holds where it is. When the feature is off for a lasting reason the batch
// is let go: holding it would re-deliver the same hooks for ever and keep WAL until the disk fills.
func (s *Service) foldWithoutStore(why string) error {
	if why == startingReason {
		return ErrNotReady
	}
	s.log.WithField("reason", why).Debug("content rebuilds are off; a batch of changes was not counted")
	return nil
}

// Ready is whether the tables are open, so the change-log listener counts changes only when it can.
func (s *Service) Ready() bool {
	st, _ := s.ready()
	return st != nil
}

// Watching is the tables the manifest names, for the change-log listener. It names none while the
// feature is off for a lasting reason, so the listener neither reads for it nor folds for it.
func (s *Service) Watching() map[string]proxy.TableSiteRebuild {
	if st, why := s.ready(); st == nil && why != startingReason {
		return nil
	}
	return s.manifest().SiteRebuild
}

// MarkDeployed records that the gateway now serves the version a rebuild asked for. A row this server
// does not know, or never sent, is left alone: the pointer may predate the rebuild table.
func (s *Service) MarkDeployed(ctx context.Context, id, version string) {
	st, _ := s.ready()
	if _, bad := uuid.FromString(id); st == nil || bad != nil {
		return
	}
	if _, err := st.MarkDeployed(ctx, id, version, s.now()); err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrNotSent) {
		s.log.WithError(err).Warn("could not record that a rebuild's deployment is live")
	}
}

// Run opens the tables and then sends until ctx ends. A check that fails turns the feature off and
// is retried; it never stops the server.
func (s *Service) Run(ctx context.Context) {
	if !s.open(ctx) {
		return
	}
	tick := time.NewTicker(s.deps.Tick)
	defer tick.Stop()
	for {
		s.Step(ctx)
		select {
		case <-ctx.Done():
			s.stop()
			return
		case <-tick.C:
		}
	}
}

// open prepares the store and the leader, retrying while the database says no. False means ctx ended
// or the feature cannot run here.
func (s *Service) open(ctx context.Context) bool {
	switch {
	case s.deps.PerTenant:
		s.off("per-tenant manifests: one process cannot follow many project databases")
	case s.deps.DSN == "" && s.deps.Leader == nil:
		s.off("no database DSN")
	}
	if st, _ := s.ready(); st != nil {
		return true
	}
	if _, why := s.ready(); why != startingReason {
		s.log.Info("content rebuilds are off: " + why)
		<-ctx.Done()
		return false
	}
	for ctx.Err() == nil {
		if err := s.prepare(ctx); err == nil {
			return true
		} else {
			s.off("cannot open the tables: " + err.Error())
			s.log.WithError(err).Warn("content rebuilds are not available yet")
		}
		select {
		case <-ctx.Done():
		case <-time.After(retryPrepareEvery):
		}
	}
	return false
}

func (s *Service) prepare(ctx context.Context) error {
	st, err := store.Open(ctx, s.deps.DSN)
	if err != nil {
		return err
	}
	if err := st.Migrate(ctx); err != nil {
		st.Close()
		return err
	}
	if s.deps.Leader == nil {
		leader, err := pgLeader(s.deps.DSN)
		if err != nil {
			st.Close()
			return err
		}
		s.deps.Leader = leader
	}
	s.Attach(NewStore(st.Pool()))
	return nil
}

// pgLeader elects the sender with a session advisory lock on a connection of its own.
func pgLeader(dsn string) (schedules.Leader, error) {
	cfg, err := pgdial.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(1)
	return leaderOn(db), nil
}

func leaderOn(db *sql.DB) schedules.Leader { return schedules.NewLeader(db, LeaderLock) }

func (s *Service) stop() {
	if s.lease == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.lease.Release(ctx)
	s.lease = nil
}

// lead takes or keeps the leadership.
func (s *Service) lead(ctx context.Context) bool {
	if s.lease != nil {
		if s.lease.Alive(ctx) {
			return true
		}
		s.lease = nil
		s.lastVisible = time.Time{}
	}
	if s.deps.Leader == nil {
		return false
	}
	lease, err := s.deps.Leader.TryAcquire(ctx)
	if err != nil {
		s.log.WithError(err).Warn("could not elect the rebuild sender")
		return false
	}
	s.lease = lease
	return lease != nil
}
