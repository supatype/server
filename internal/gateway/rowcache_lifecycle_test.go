package gateway

import (
	"context"
	"errors"
	"testing"

	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data"
	"github.com/supatype/server/internal/data/keyspace"
	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/rowcachelife"
)

// The feed is the project keyspace when there is one, and nothing when there is not, so the response
// cache bypasses rather than waiting for a message nobody will publish.
func TestTheFeedIsSubscribedOnlyOnAKeyspaceThatIsThere(t *testing.T) {
	ks := keyspacetest.New()
	if got := feedOf(ks); got != keyspace.Client(ks) {
		t.Errorf("feedOf(a live keyspace) = %v, want that keyspace", got)
	}
	if got := feedOf(keyspace.Unavailable()); got != nil {
		t.Errorf("feedOf(no keyspace) = %v, want nil", got)
	}
	down := keyspacetest.New()
	down.Unavailable = true
	if got := feedOf(down); got != nil {
		t.Errorf("feedOf(an unavailable keyspace) = %v, want nil", got)
	}
}

// A server with no database of its own has no lifecycle, and the shared gateway has none whatever it holds.
func TestNoLifecycleWithoutADatabase(t *testing.T) {
	if lc := newRowCacheLifecycle(&config.Config{}, &data.Resources{}, nil, false); lc != nil {
		t.Error("a server with no database got a lifecycle")
	}
	if lc := newRowCacheLifecycle(&config.Config{}, &data.Resources{}, nil, true); lc != nil {
		t.Error("the shared gateway got a lifecycle")
	}
}

func TestNoLifecycleMeansNoDepsOptions(t *testing.T) {
	if opts := lifecycleOptions(nil); opts != nil {
		t.Errorf("got %d options for no lifecycle", len(opts))
	}
}

// A lifecycle supplies the invalidation, the explicit reconcile and the allowlist's reconcile.
func TestALifecycleSuppliesWhatTheDepsNeed(t *testing.T) {
	lc := rowcachelife.New(rowcachelife.Config{Manifests: newLiveManifests(&proxy.RouteManifest{}), Database: "postgres"}, false, true)
	var d Deps
	for _, opt := range lifecycleOptions(lc) {
		opt(&d)
	}
	if d.Invalidation == nil || d.RowCacheReconcile == nil || d.RowCacheSync == nil {
		t.Errorf("invalidation=%v reconcile=%v sync=%v, want all three set", d.Invalidation, d.RowCacheReconcile != nil, d.RowCacheSync != nil)
	}
}

// With no admin pool the lifecycle reads nothing, and says so as a nil database, not a typed nil.
func TestNoPoolIsANilDatabase(t *testing.T) {
	if db := poolOf(&data.Resources{}); db != nil {
		t.Errorf("poolOf with no pool = %v, want a nil interface", db)
	}
}

// The feed's messages name the database the SQL connection string names.
func TestTheFeedListensForTheDatabaseTheDSNNames(t *testing.T) {
	for _, c := range []struct {
		name string
		cfg  config.Config
		want string
	}{
		{"the SQL connection string", config.Config{SQLDatabaseURL: "postgres://u:p@localhost:5432/appdb?sslmode=disable"}, "appdb"},
		{"the database connection string when there is no SQL one", config.Config{DatabaseURL: "postgres://u:p@localhost:5432/otherdb"}, "otherdb"},
		{"no connection string", config.Config{}, ""},
		{"a connection string that cannot be read", config.Config{SQLDatabaseURL: "postgres://u:p@localhost:notaport/db"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := databaseName(&c.cfg); got != c.want {
				t.Errorf("databaseName = %q, want %q", got, c.want)
			}
		})
	}
}

type scriptedStore struct {
	cfg apiconfig.ApiConfig
	err error
}

func (s scriptedStore) Get(context.Context) (apiconfig.ApiConfig, error) { return s.cfg, s.err }
func (scriptedStore) Set(context.Context, apiconfig.ApiConfig) error     { return nil }

// The stored schema is used when it is named, and the default when the store cannot say.
func TestTheStoredSchemaFallsBackToTheDefault(t *testing.T) {
	def := apiconfig.DefaultApiConfig().Rest.Schema
	named := apiconfig.DefaultApiConfig()
	named.Rest.Schema = "app"
	blank := apiconfig.DefaultApiConfig()
	blank.Rest.Schema = ""
	for _, c := range []struct {
		name  string
		store scriptedStore
		want  string
	}{
		{"a schema the configuration names", scriptedStore{cfg: named}, "app"},
		{"a configuration that names none", scriptedStore{cfg: blank}, def},
		{"a store that cannot be read", scriptedStore{cfg: named, err: errors.New("keyspace down")}, def},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := storedSchema(c.store); got != c.want {
				t.Errorf("storedSchema = %q, want %q", got, c.want)
			}
		})
	}
}
