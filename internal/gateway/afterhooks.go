package gateway

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/pgdial"
	"github.com/supatype/server/internal/proxy"
)

// WithAfterHookListener gives the gateway the change-log listener the bootstrap started, so the
// request path leaves after hooks to it once it is active.
func WithAfterHookListener(l *changelog.Listener) DepsOption {
	return func(d *Deps) { d.AfterHookListener = l }
}

// newAfterHookListener builds the change-log listener for a single-project server, or nil where it
// cannot run: no database to read, or a server answering for many tenants from one process, whose
// databases one listener cannot follow. Nil keeps after hooks on the request path. It reads on
// ChangeLogDSN, which is a replication login of its own where the SQL DSN's role has none.
func newAfterHookListener(
	cfg *config.Config,
	manifest func() *proxy.RouteManifest,
	inProcessDeno bool,
	perTenant bool,
	opts ...func(*changelog.Config),
) *changelog.Listener {
	dsn := cfg.ChangeLogDSN()
	switch {
	case perTenant:
		changelog.Log().Info("per-tenant manifests: after hooks stay on the request path")
		return nil
	case dsn == "":
		changelog.Log().Info("no database DSN: after hooks stay on the request path")
		return nil
	}
	lc := listenerConfig(cfg, dsn, orEmptyManifest(manifest), inProcessDeno)
	for _, opt := range opts {
		opt(&lc)
	}
	return changelog.New(lc)
}

// hookResolver turns a hook function name into the URL to call, from the manifest the bootstrap holds
// at the time of the call. The change-log listener and the integrations event worker share it.
func hookResolver(cfg *config.Config, manifest func() *proxy.RouteManifest, inProcessDeno bool) func(string) (string, error) {
	return func(function string) (string, error) {
		return hookUpstreamURL(cfg, manifest(), function, inProcessDeno)
	}
}

// listenerConfig reads every per-batch fact from the manifest the bootstrap holds.
func listenerConfig(cfg *config.Config, dsn string, manifest func() *proxy.RouteManifest, inProcessDeno bool) changelog.Config {
	stores := newHookStores(cfg)
	return changelog.Config{
		DSN:    dsn,
		Schema: func() string { return manifest().Schema },
		Hooks: func() map[string]modelhooks.TableHooksView {
			return modelhooks.ViewsFromManifest(manifest().Hooks)
		},
		Shapes:  func() modelhooks.ShapeFunc { return modelhooks.ShapesFromManifest(manifest()) },
		Resolve: hookResolver(cfg, manifest, inProcessDeno),
		// A hook with no timeout of its own gets the listener's default here, not the two seconds a
		// request-path hook gets.
		Dispatcher:       hookDispatcher(cfg).WithDefaultTimeout(changelog.AfterHookTimeout),
		FiredOnRequest:   modelhooks.NewRequestPathMarks(cfg.JWTSecret).Verify,
		DeadLetters:      stores.deadLetters,
		Queue:            stores.queue,
		CloseDeadLetters: stores.close,
	}
}

// hookStores is where the listener keeps what it cannot send yet. All nil where there is no login to
// keep it with: a delivery that gives up is then only logged, and a large save is sent as it is read.
type hookStores struct {
	deadLetters changelog.DeadLetterStore
	queue       changelog.QueueStore
	// close closes the pool both share.
	close func()
}

// newHookStores keeps dead letters and queued saves in the project database over its SQL login, since
// the change-log login may be a replication-only role with no rights on tables.
//
// This is deliberately not txwrite.OpenPool. That helper refuses any login that is a superuser, bypasses
// row rules or is a member of another role, which is right for the app data path and wrong here: the
// SQL login is an owner or admin role by design, and these tables are server bookkeeping that needs it.
func newHookStores(cfg *config.Config) hookStores {
	dsn := cfg.SQLDSN()
	if dsn == "" {
		return hookStores{}
	}
	return openHookStores(dsn, hookStoreConns)
}

// hookStoreConns is how many connections the pool may hold. Dead letters are rare, and a queued call
// needs one only to be read and to be recorded, so two is plenty.
const hookStoreConns = 2

// openHookStores opens the pool on dsn, holding at most maxConns connections. It connects lazily, so a
// database that is down surfaces on first use, not here.
func openHookStores(dsn string, maxConns int32) hookStores {
	pc, err := pgdial.ParsePoolConfig(dsn)
	if err != nil {
		changelog.Log().WithError(err).Warn("cannot keep after-hook dead letters or queue large saves: the SQL connection string is not valid")
		return hookStores{}
	}
	pc.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(context.Background(), pc)
	if err != nil {
		changelog.Log().WithError(err).Warn("cannot keep after-hook dead letters or queue large saves: the pool did not open")
		return hookStores{}
	}
	return hookStores{deadLetters: changelog.NewPGStore(pool), queue: changelog.NewPGQueue(pool), close: pool.Close}
}

// newAfterRows is how the request path decides whether to fire an after hook and what rows to show.
// Read per request through d, so a listener supplied by option after NewDeps is still seen.
func newAfterRows(d *Deps) *modelhooks.AfterRows {
	return &modelhooks.AfterRows{
		ChangeLogActive: func() bool { return d.AfterHookListener.Active() },
		Shapes: func(req *http.Request) modelhooks.ShapeFunc {
			return modelhooks.ShapesFromManifest(d.ManifestFor(req))
		},
		Reader: modelhooks.NewRowReader(
			func(req *http.Request) string { return PostgRESTUpstream(d.ManifestFor(req), d.Config) },
			d.RestSchema,
			d.Config.ServiceRoleKey,
			nil,
		),
		Marks: modelhooks.NewRequestPathMarks(d.Config.JWTSecret),
	}
}

// orEmptyManifest never hands the listener a nil manifest, which would otherwise be a panic in a
// background goroutine with no request to fail instead.
func orEmptyManifest(manifest func() *proxy.RouteManifest) func() *proxy.RouteManifest {
	return func() *proxy.RouteManifest {
		if m := manifest(); m != nil {
			return m
		}
		return &proxy.RouteManifest{Schema: "public"}
	}
}
