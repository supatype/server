package gateway

import (
	"context"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data"
	"github.com/supatype/server/internal/data/keyspace"
	"github.com/supatype/server/internal/pgdial"
	"github.com/supatype/server/internal/rowcache"
	"github.com/supatype/server/internal/rowcachelife"
	"github.com/supatype/server/internal/tablefeed"
)

// newRowCacheLifecycle builds what follows the manifest in the database (row cache registrations, and the
// policies the response cache invalidates by), or nil where it does not apply. See rowcachelife.
func newRowCacheLifecycle(cfg *config.Config, resources *data.Resources, live *liveManifests, perTenantManifest bool) *rowcachelife.Lifecycle {
	store := apiConfigStore(cfg, resources.PlatformCache())
	return rowcachelife.New(rowcachelife.Config{
		Manifests:    live,
		ManifestPath: cfg.ManifestPath,
		DB:           func() rowcache.DB { return poolOf(resources) },
		Schema:       func() string { return storedSchema(store) },
		Database:     databaseName(cfg),
		Feed:         feedOf(resources.Cache()),
	}, perTenantManifest, resources.HasDatabase())
}

// feedOf is the keyspace the table-change feed is subscribed on, or nil with none configured: there is
// nothing to subscribe to, and the response cache bypasses.
func feedOf(ks keyspace.Client) tablefeed.Source {
	if !ks.Available() {
		return nil
	}
	return ks
}

// lifecycleOptions are the Deps a lifecycle supplies: the invalidation for the response cache, and the
// explicit reconcile for the admin API. None where there is no lifecycle.
func lifecycleOptions(lc *rowcachelife.Lifecycle) []DepsOption {
	if lc == nil {
		return nil
	}
	return []DepsOption{WithInvalidation(lc.Tracker()), WithRowCacheReconcile(lc.ReconcileNow), WithRowCacheSync(lc.Pass)}
}

// poolOf is the admin pool as the narrow interface the lifecycle reads through, or nil with no database.
// The conversion is explicit because a typed nil pointer in an interface is not a nil interface.
func poolOf(resources *data.Resources) rowcache.DB {
	pool, err := resources.AdminPool()
	if err != nil || pool == nil {
		return nil
	}
	return pool
}

// databaseName is the database the server's SQL connection string names, which is what the table-change
// feed's messages name. Empty when there is none, and then the response cache has no way to be told of a
// write and bypasses.
func databaseName(cfg *config.Config) string {
	dsn := cfg.SQLDSN()
	if dsn == "" {
		return ""
	}
	pc, err := pgdial.ParseConfig(dsn)
	if err != nil {
		logrus.WithError(err).Warn("serve: the SQL connection string could not be read, so the response cache has no table-change feed")
		return ""
	}
	return pc.Database
}

// storedReadTimeout bounds a read of the stored configuration. A keyspace that hangs must not hold a
// reconcile pass, which holds the turn every other pass waits for.
const storedReadTimeout = 5 * time.Second

// storedSchema is the schema the stored REST configuration names, or the default when it cannot be read.
// The lifecycle prefers it only when it is not the default, as the REST path does.
func storedSchema(store apiconfig.Store) string {
	def := apiconfig.DefaultApiConfig().Rest.Schema
	ctx, cancel := context.WithTimeout(context.Background(), storedReadTimeout)
	defer cancel()
	api, err := store.Get(ctx)
	if err != nil || api.Rest.Schema == "" {
		return def
	}
	return api.Rest.Schema
}
