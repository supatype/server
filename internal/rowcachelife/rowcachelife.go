// Package rowcachelife keeps what the database holds for the caches in step with the route manifest the
// server is running, with no one asking.
//
// Two things follow the manifest. The row cache's registrations must match the tables the schema declares
// `rows: true` for (rowcache.Syncer). The response cache must learn which tables each row policy reads, so
// that a write to one of them clears the answers that depended on it (tablefeed.Tracker). Both need the
// project's own database, so neither runs on the shared multi-tenant gateway, which has none.
//
// It is a package of its own, and takes the manifest holder as an interface, so that what it does when a
// manifest goes live can be tested without a gateway.
package rowcachelife

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/cacheceiling"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/rowcache"
	"github.com/supatype/server/internal/tablefeed"
)

// policyRefreshTimeout bounds one read of the policy catalogue.
const policyRefreshTimeout = 30 * time.Second

// ErrManifest is why an explicit reconcile could not re-read the manifest.
var ErrManifest = errors.New("the route manifest could not be re-read")

// Manifests is the holder of the manifest being served: *gateway.liveManifests in a running server.
type Manifests interface {
	// OnInstalled registers fn to run, without waiting on anything, whenever a manifest goes live.
	OnInstalled(fn func())
	// Served is the manifest requests are answered from.
	Served() *proxy.RouteManifest
	// ReloadFile re-reads the manifest file and applies it.
	ReloadFile(path string) error
}

// Config is what a lifecycle needs.
type Config struct {
	Manifests    Manifests
	ManifestPath string
	// DB is the project's Postgres, resolved when used. Nil, or a nil result, is "no database".
	DB func() rowcache.DB
	// Schema is the schema the REST API serves.
	Schema func() string
	// Database is the name of the database the SQL connection string names, which the table-change feed's
	// messages must name to be heard. Empty means the response cache has no way to learn of a write.
	Database string
	// Feed is the project keyspace the feed is subscribed on. Nil means no subscription is made.
	Feed tablefeed.Source
	// Every is the interval of the periodic work. Zero means rowcache.DefaultEvery.
	Every time.Duration
	// Retry paces a failing reconcile. The zero value means rowcache.DefaultBackoff.
	Retry rowcache.Backoff
	// FeedTiming paces the feed subscription. The zero value means tablefeed.DefaultTiming.
	FeedTiming tablefeed.Timing
}

// Lifecycle is the manifest-following work of one server.
type Lifecycle struct {
	cfg     Config
	syncer  *rowcache.Syncer
	tracker *tablefeed.Tracker
}

// New builds a lifecycle, or returns nil where it does not apply: the shared multi-tenant gateway has no
// tenant database, and a server with no SQL connection string has no database at all.
func New(cfg Config, perTenantManifest, hasDatabase bool) *Lifecycle {
	if perTenantManifest || !hasDatabase {
		return nil
	}
	if cfg.Every <= 0 {
		cfg.Every = rowcache.DefaultEvery
	}
	if cfg.FeedTiming.RetryFirst <= 0 {
		cfg.FeedTiming = tablefeed.DefaultTiming
	}
	lc := &Lifecycle{cfg: cfg}
	lc.syncer = rowcache.NewSyncer(rowcache.SyncerConfig{
		DB:     cfg.DB,
		Schema: cfg.Schema,
		Tables: func() []string { return cacheceiling.RowCacheTables(cfg.Manifests.Served().Cache) },
		Every:  cfg.Every,
		Retry:  cfg.Retry,
	})
	if cfg.Database != "" {
		lc.tracker = tablefeed.NewTracker(cfg.Database)
	}
	return lc
}

// Tracker is what the response cache invalidates by, or nil when there is no database name to listen for.
func (lc *Lifecycle) Tracker() *tablefeed.Tracker { return lc.tracker }

// Start runs the lifecycle until ctx is done: the periodic work on goroutines of its own, tracked by wg,
// and one pass now for the manifest the server booted with. It follows every manifest that goes live
// after this.
func (lc *Lifecycle) Start(ctx context.Context, wg *sync.WaitGroup) {
	lc.cfg.Manifests.OnInstalled(lc.manifestInstalled(ctx))
	spawn(wg, func() { lc.syncer.Run(ctx) })
	if lc.tracker != nil {
		if lc.cfg.Feed != nil {
			spawn(wg, func() { lc.tracker.Run(ctx, lc.cfg.Feed, lc.cfg.FeedTiming) })
		}
		spawn(wg, func() { lc.refreshPoliciesEvery(ctx) })
	}
	lc.manifestInstalled(ctx)()
}

func spawn(wg *sync.WaitGroup, fn func()) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		fn()
	}()
}

// manifestInstalled is what to do when a manifest goes live: ask for a reconcile and a fresh read of the
// policies. Neither waits: the install holds the manifest lock, and serving must never stop for a database.
func (lc *Lifecycle) manifestInstalled(ctx context.Context) func() {
	return func() {
		lc.syncer.Trigger()
		if lc.tracker != nil {
			go lc.refreshPolicies(ctx)
		}
	}
}

// refreshPoliciesEvery re-reads the policies on a tick, which is what notices a policy changed in the
// database by hand rather than by a push.
func (lc *Lifecycle) refreshPoliciesEvery(ctx context.Context) {
	tick := time.NewTicker(lc.cfg.Every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			lc.refreshPolicies(ctx)
		}
	}
}

func (lc *Lifecycle) refreshPolicies(ctx context.Context) {
	var db rowcache.DB
	if lc.cfg.DB != nil {
		db = lc.cfg.DB()
	}
	if db == nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, policyRefreshTimeout)
	defer cancel()
	if err := lc.tracker.RefreshPolicies(rctx, db); err != nil {
		logrus.WithError(err).Warn("rowcachelife: reading the row policies failed, the response cache bypasses tables it knows nothing about")
	}
}

// ReconcileNow is the explicit reconcile: it re-reads the manifest, applies it, and reconciles against it
// before answering, so the result describes the manifest as it is now and not as it was at boot.
func (lc *Lifecycle) ReconcileNow(ctx context.Context) (rowcache.Outcome, error) {
	if err := lc.cfg.Manifests.ReloadFile(lc.cfg.ManifestPath); err != nil {
		return rowcache.Outcome{}, errors.Join(ErrManifest, err)
	}
	return lc.syncer.Pass(ctx)
}
