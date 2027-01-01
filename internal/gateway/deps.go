package gateway

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/admin"
	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/corsorigins"
	"github.com/supatype/server/internal/data"
	"github.com/supatype/server/internal/data/keyspace"
	"github.com/supatype/server/internal/deno"
	"github.com/supatype/server/internal/emaildesigns"
	"github.com/supatype/server/internal/emailoutbox"
	"github.com/supatype/server/internal/functions"
	"github.com/supatype/server/internal/integrations"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/outerhealth"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/restcache"
	"github.com/supatype/server/internal/rowcache"
	"github.com/supatype/server/internal/schedules"
	"github.com/supatype/server/internal/siterebuild"
	"github.com/supatype/server/internal/sqlrunner"
	"github.com/supatype/server/internal/studioauth"
	"github.com/supatype/server/internal/studiobootstrap"
	"github.com/supatype/server/internal/studiomembers"
	"github.com/supatype/server/internal/tablefeed"
	"github.com/supatype/server/internal/txwrite"
	"github.com/supatype/server/internal/webhooks"
)

// Deps is everything the mounts need.
//
// It exists because the builder took eight parameters and then derived another
// half-dozen values inline, which meant the derivations were interleaved with
// the mounting and each mount could quietly depend on anything declared above
// it. Deriving once, up front, is what lets the route table below be a list
// rather than a script.
type Deps struct {
	Config       *config.Config
	ManifestFor  func(*http.Request) *proxy.RouteManifest
	HealthProbes func() outerhealth.ProbeConfig
	Auth         http.Handler
	Deno         *deno.Manager
	Version      string
	Resources    *data.Resources
	SendEmail    http.Handler

	// Derived once by NewDeps.

	// APIStore is the on-disk API configuration the admin API edits and the REST
	// mount reads.
	APIStore apiconfig.Store
	// MCPSwitch is the app MCP's runtime switch, per tenant, laid over the pushed manifest.
	MCPSwitch apiconfig.MCPSwitchStore
	// Cache is the project's keyspace, where cached responses are stored. Never
	// nil; see data.Resources.Cache.
	Cache keyspace.Client
	// PlatformCache is the platform keyspace: where the tenant configuration and
	// the wrapped DB credentials live. Never nil.
	//
	// Both are here because the response cache needs both and for different
	// reasons: what it stores belongs to the project, while whether it is allowed
	// to store anything at all is read from the tenant configuration, which is
	// platform state. Handing it one client for both is the mistake this field
	// exists to prevent: on a split deployment the tenant config simply is not in
	// the project keyspace, and a miss there is indistinguishable from a tenant
	// nobody ever published, which turns the cache off for every paid project.
	PlatformCache keyspace.Client
	// CacheStats counts what the response cache did, per table. It is the only
	// source of that number: pg_keyspace counts per keyspace and worker, and
	// the key it counts is opaque to it, so the table has to be counted here
	// where it is still in the clear. Both the REST mount that fills it and the
	// admin route that reports it read this one counter.
	CacheStats *restcache.Counter
	// Studio is the Studio auth configuration, including membership.
	Studio studioauth.Config
	// Hooks runs a project's schema-declared model hooks around a REST write.
	Hooks func(http.Handler) http.Handler
	// HookCallback serves previous(), or is nil when it could not be built.
	HookCallback *modelhooks.Callback
	// AfterHookListener delivers after hooks from the change log, or is nil where it cannot run.
	// Set by WithAfterHookListener.
	AfterHookListener *changelog.Listener
	// Integrations serves the events, connection-key and erasure routes, or is nil where the bootstrap
	// built none (a test mux). Set by WithIntegrations.
	Integrations *integrations.Service
	// Schedules serves the timed jobs' admin routes, or is nil where the bootstrap built none (a test
	// mux). Set by WithSchedules.
	Schedules *schedules.Service
	// Webhooks serves the schema-declared webhook admin routes, or is nil where the bootstrap built
	// none (a test mux). Set by WithWebhooks.
	Webhooks *webhooks.Service
	// EmailOutbox serves the history of sent emails beside them, or is nil likewise. Set by WithEmails.
	EmailOutbox *emailoutbox.Service
	// Emails serves the email design admin routes, or is nil where the bootstrap built none (a test
	// mux). Set by WithEmails.
	Emails *emaildesigns.Service
	// SiteRebuilds serves the content rebuild routes, or is nil where the bootstrap built none (a test
	// mux). Set by WithSiteRebuilds.
	SiteRebuilds *siterebuild.Service
	// Invalidation tells the response cache which tables an answer depends on and whether any changed.
	// Nil where the server has no database to learn it from, and then nothing is cached. Set by
	// WithInvalidation.
	Invalidation restcache.Invalidation
	// RowCacheReconcile re-reads the manifest and reconciles the row cache against it. Nil on a gateway
	// with no database of its own. Set by WithRowCacheReconcile.
	RowCacheReconcile func(context.Context) (rowcache.Outcome, error)
	// RowCacheSync reconciles a named set in the lifecycle's own turn, for the allowlist PATCH. Set by
	// WithRowCacheSync.
	RowCacheSync admin.RowCacheSync
	// Baseline is the manifest with no request in hand, used by the mounts whose
	// existence is decided once at startup rather than per tenant.
	Baseline *proxy.RouteManifest

	// Router is the assembled mux. The Studio proxy fronts every service on it,
	// so it needs the router it is itself mounted on. Set by Build before the
	// mounts run.
	Router http.Handler

	// CORS decides which browser origins may call the API outside dev mode, and is what the
	// origins API reads and edits. Without WithCORSPolicy it is the configured origins alone.
	CORS *corsorigins.Policy

	// APIExternalURL is the auth service's API_EXTERNAL_URL, the public address the deployment
	// answers on when SUPATYPE_URL is not set. Set by WithAPIExternalURL.
	APIExternalURL string
	// SiteURL is the auth service SITE_URL. Set by WithSiteURL.
	SiteURL string

	// MCPKeys is the per-user API key table, and MCPIssuer the issuer of the project's tokens. Set by
	// WithAppMCP; without them the app MCP refuses key exchange and judges no issuer.
	MCPKeys   MCPKeyStore
	MCPIssuer string
	// MCPHosts are the resources (or origins) the project's auth server accepts, its allowed resources:
	// the origins of the verified custom domains an app audience may name. Set by WithAppMCPHosts.
	MCPHosts []string
	// AppMCP verifies and serves app MCP calls. Built by Build, or on first use by a route.
	AppMCP *appMCP
	// TxWrite is the app MCP's transaction path (internal/txwrite): SQL tools and bulk calls run on it. Built on
	// first use from the data pool and the hook rules the REST middleware uses; WithTxWrite or a test may set it.
	TxWrite *txwrite.Executor
	txOnce  sync.Once
	// ConsentCaptcha reads the auth service's captcha settings for the consent page config. Nil means none.
	ConsentCaptcha func() *conf.CaptchaConfiguration
}

// DepsOption sets something NewDeps cannot derive from its arguments.
type DepsOption func(*Deps)

// WithCORSPolicy gives the gateway the CORS policy the server built: the site URL and the
// database the saved list lives in, which only the bootstrap holds.
func WithCORSPolicy(policy *corsorigins.Policy) DepsOption {
	return func(d *Deps) { d.CORS = policy }
}

// WithAPIExternalURL gives the gateway the auth service's external URL, which the bootstrap
// loads with the auth configuration rather than with the gateway's.
func WithAPIExternalURL(externalURL string) DepsOption {
	return func(d *Deps) { d.APIExternalURL = externalURL }
}

// WithSessionCheck gives Studio the check that a token's session is still live, so signing out
// or revoking a session cuts access at once rather than at the token's exp. The bootstrap holds
// the auth database connection and the session rules; NewDeps does not.
func WithSessionCheck(check studioauth.SessionCheck) DepsOption {
	return func(d *Deps) { d.Studio.SessionCheck = check }
}

// WithManifestFor gives a router with no per-request manifest of its own the one to answer from. The
// app listener has none: it is handed the live manifest, whatever the request says.
func WithManifestFor(manifestFor func(*http.Request) *proxy.RouteManifest) DepsOption {
	return func(d *Deps) { d.ManifestFor = manifestFor }
}

// WithSiteURL gives the gateway the auth service's SITE_URL, which the bootstrap loads with the
// auth configuration rather than with the gateway's. Studio shows it on its General settings.
func WithSiteURL(siteURL string) DepsOption {
	return func(d *Deps) { d.SiteURL = siteURL }
}

// NewDeps resolves everything the mounts share.
func NewDeps(
	cfg *config.Config,
	manifestFor func(*http.Request) *proxy.RouteManifest,
	healthProbes func() outerhealth.ProbeConfig,
	authHandler http.Handler,
	denoManager *deno.Manager,
	version string,
	resources *data.Resources,
	sendEmailHook http.Handler,
	opts ...DepsOption,
) *Deps {
	d := &Deps{
		Config:        cfg,
		ManifestFor:   manifestFor,
		HealthProbes:  healthProbes,
		Auth:          authHandler,
		Deno:          denoManager,
		Version:       version,
		Resources:     resources,
		SendEmail:     sendEmailHook,
		APIStore:      apiConfigStore(cfg, resources.PlatformCache()),
		MCPSwitch:     mcpSwitchStore(cfg, resources.PlatformCache()),
		Cache:         resources.Cache(),
		PlatformCache: resources.PlatformCache(),
		CacheStats:    restcache.NewCounter(),
		Baseline:      manifestFor(nil),
	}
	d.Studio = newStudioConfig(cfg, resources)
	d.HookCallback = newHookCallback(d)
	d.Hooks = newHookMiddleware(d)
	for _, opt := range opts {
		opt(d)
	}
	if d.CORS == nil {
		d.CORS = DefaultCORSPolicy(cfg, nil, "")
	}
	return d
}

// newStudioConfig resolves Studio capability from `_supatype.studio_members`
// rather than from the token's claims. Without a database there is nothing to
// read, so the legacy claim path stays in place instead of locking the
// deployment out of its own Studio.
func newStudioConfig(cfg *config.Config, resources *data.Resources) studioauth.Config {
	studioCfg := studioauth.ConfigFromServer(cfg)
	members := studiomembers.NewStore(resources)
	studioCfg.Members = members
	studioCfg.Resources = resources
	studioCfg.StoredAdminConfig = studioauth.CachedAdminConfig(storedAdminConfigFor(resources), adminConfigCacheTTL)
	remote := cloudRoleLookup(cfg)
	switch {
	case remote != nil:
		studioCfg.StudioRole = studiomembers.WithFallback(members.Lookup, remote.Lookup)
		logrus.Info("mux: Studio capability from _supatype.studio_members, then the control plane")
	case members.Available():
		studioCfg.StudioRole = members.Lookup
		logrus.Info("mux: Studio capability resolved from _supatype.studio_members")
	default:
		logrus.Warn("mux: no database DSN, Studio capability falls back to JWT claims")
	}
	return studioCfg
}

// RestSchema is the schema a REST request resolves to: the admin API's override
// if one is set, otherwise the tenant manifest's, otherwise public.
func (d *Deps) RestSchema(req *http.Request) string {
	schema := d.ManifestFor(req).Schema
	if schema == "" {
		schema = "public"
	}
	// Compared against the default, not merely against empty: the stored
	// configuration is DefaultApiConfig when a project has never touched the
	// admin API, and its schema is "public". Testing for non-empty therefore
	// made that default beat the tenant's own manifest, so a managed tenant
	// whose manifest said "app" had every REST request sent to public. This is
	// the same rule RestMaxRows already applies.
	if restCfg, err := d.APIStore.Get(req.Context()); err == nil &&
		restCfg.Rest.Schema != "" && restCfg.Rest.Schema != apiconfig.DefaultApiConfig().Rest.Schema {
		return restCfg.Rest.Schema
	}
	return schema
}

// RestMaxRows is the row cap to ask PostgREST for, or empty when the configured
// value is the default and there is nothing to say.
func (d *Deps) RestMaxRows(req *http.Request) string {
	restCfg, err := d.APIStore.Get(req.Context())
	if err != nil {
		return ""
	}
	if restCfg.Rest.MaxRows > 0 && restCfg.Rest.MaxRows != apiconfig.DefaultApiConfig().Rest.MaxRows {
		return itoa(restCfg.Rest.MaxRows)
	}
	return ""
}

// MaskedFields binds the schema's read-restriction classification to this
// gateway's resources, so the middleware that writes the header takes the
// answer as a value rather than reaching for a database of its own.
func (d *Deps) MaskedFields(ctx context.Context) (map[string][]studiobootstrap.FieldMask, bool) {
	return studiobootstrap.MaskedFields(ctx, d.Resources)
}

// storedAdminConfig reads the admin config the last push recorded in the database, which is the
// only copy a push linked from another machine can leave. With no database configured there is no
// stored copy to read, so the file alone decides: asking would fail with data.ErrNoDatabase, which
// reads as an unreachable database and turns "nothing pushed" into a 500.
func (d *Deps) storedAdminConfig() studioauth.StoredAdminConfig {
	return storedAdminConfigFor(d.Resources)
}

func storedAdminConfigFor(resources *data.Resources) studioauth.StoredAdminConfig {
	if !resources.HasDatabase() {
		return nil
	}
	return studioauth.StoredAdminConfigFrom(func(ctx context.Context) (*studiobootstrap.Snapshot, error) {
		return studiobootstrap.LoadSnapshot(ctx, resources)
	})
}

// AdminPool hands out the admin pool as the narrow interface the SQL runner
// asks for. Resolved per request, not at mount time: a deployment with no
// database answers 503 rather than failing to start.
//
// The conversion is explicit because a typed nil pointer in an interface is not
// a nil interface, and the runner tests its argument for neither.
func (d *Deps) AdminPool() (sqlrunner.Pool, error) {
	pool, err := d.Resources.AdminPool()
	if err != nil {
		return nil, err
	}
	return pool, nil
}

// EditorPool hands out the pool the Studio SQL editor runs statements on, as
// the same narrow interface and with the same explicit nil conversion as
// AdminPool. The read-only metadata routes stay on AdminPool.
func (d *Deps) EditorPool() (sqlrunner.Pool, error) {
	pool, err := d.Resources.EditorPool()
	if err != nil {
		return nil, err
	}
	return pool, nil
}

// apiConfigStore picks where the API configuration is kept.
//
// The platform keyspace when this is a single-tenant managed pod that has one, and a file
// otherwise. That is not a preference between two equal options: on a managed pod the file is on
// the container's own filesystem with no volume mounted for it, so every restart brought the
// process back with DefaultApiConfig() and silently turned the REST response cache off for the
// whole project. The keyspace is durable (everything under `tenant:` is, by plan decision D4),
// reachable from every replica, and already holds this pod's tenant config beside it.
//
// The file is still right for dev and self-host, where the working directory persists and is the
// thing a developer expects to edit.
//
// Both conditions are required. Without a project ref there is no key to write under; a
// multi-tenant pod resolves its tenant per request, and one shared api_config key would give every
// tenant the last one's settings. Without a reachable keyspace there is nothing to write to, and a
// store that errors on every read is worse than a file that merely forgets.
func apiConfigStore(cfg *config.Config, platform keyspace.Client) apiconfig.Store {
	ref := strings.TrimSpace(cfg.ManagedProjectRef)
	if ref != "" && strings.TrimSpace(cfg.Mode) == "managed" && platform != nil && platform.Available() {
		return apiconfig.NewKeyspaceStore(platform, platform.Layout().Tenant(ref, keyspace.KeyAPIConfig))
	}
	return apiconfig.NewFileStore(cfg.ApiConfigPath)
}

// mcpSwitchStore picks where the app MCP's runtime switch is kept: the platform keyspace on a managed
// deployment that has one, under the tenant the request names, and a file otherwise. A managed deployment never falls back
// to the file, even with no keyspace at start: the keyspace store fails closed per call (see
// apiconfig.SelectMCPSwitchStore). Unlike apiConfigStore it is keyed per request, so one server answering many tenants under header tenancy
// keeps each tenant's switch apart.
func mcpSwitchStore(cfg *config.Config, platform keyspace.Client) apiconfig.MCPSwitchStore {
	var kv apiconfig.KV
	// With no keyspace the store is unavailable before it ever names a key, so there is none to build.
	var key func(string) string
	if platform != nil {
		layout := platform.Layout()
		kv = platform
		key = func(tenant string) string { return layout.Tenant(tenant, keyspace.KeyMCPSwitch) }
	}
	managed := strings.TrimSpace(cfg.Mode) == "managed"
	return apiconfig.SelectMCPSwitchStore(managed, kv, key, filepath.Join(filepath.Dir(cfg.ApiConfigPath), "mcp-switch.json"))
}

// KeyspaceMonitor hands out the admin pool as the read path to pg_keyspace's
// monitoring views, or nothing when this deployment has no database.
//
// Resolved at mount time rather than per request, because the routes it feeds
// render "unavailable" as a first-class state: a deployment without the
// extension is a supported deployment, not a 503 to explain.
//
// The nil is returned explicitly, for the same reason AdminPool converts
// explicitly: a typed nil pointer placed in an interface is not a nil
// interface, and the handler's nil check would pass straight through to a
// method call on nothing.
func (d *Deps) KeyspaceMonitor() admin.StatsQuerier {
	pool, err := d.Resources.AdminPool()
	if err != nil || pool == nil {
		return nil
	}
	return pool
}

// DraftTables binds the drafts classification to this gateway's resources, for
// the middleware that names create_record on a refused insert into one.
func (d *Deps) DraftTables(ctx context.Context) (map[string]bool, bool) {
	return studiobootstrap.DraftTables(ctx, d.Resources)
}

// IdentityScopedTables binds the caller-dependence classification to this
// gateway's resources, so the REST cache takes the answer as a value rather
// than reaching for a database of its own.
func (d *Deps) IdentityScopedTables(ctx context.Context) (map[string]bool, bool) {
	return studiobootstrap.IdentityScopedTables(ctx, d.Resources)
}

// FunctionLogs is the edge-function worker as a log source, or nothing when
// edge functions are disabled.
//
// The conversion happens here, where the concrete type is still visible,
// because a nil *deno.Manager placed in an interface is not a nil interface:
// the receiving package's nil check would pass and the first method call would
// panic. The same normalisation is why Cache and AdminPool exist.
func (d *Deps) FunctionLogs() functions.LogSource {
	if d.Deno == nil {
		return nil
	}
	return d.Deno
}

// cloudRoleLookup is the control plane role lookup, or nil when this is not a managed
// gateway or the URL and token are not both set (self-host is unchanged).
func cloudRoleLookup(cfg *config.Config) *studiomembers.RemoteRoles {
	if strings.TrimSpace(cfg.Mode) != "managed" {
		return nil
	}
	endpoint, token := strings.TrimSpace(cfg.StudioRoleURL), cfg.StudioRoleToken.Reveal()
	if endpoint == "" || strings.TrimSpace(token) == "" {
		return nil
	}
	return studiomembers.NewRemoteRoles(endpoint, token)
}

// adminConfigCacheTTL is how long Studio admission reuses the stored admin config. It changes only
// on a push.
const adminConfigCacheTTL = 5 * time.Second

// WithConsentCaptcha gives the gateway the auth service's captcha settings, read per request, so
// the consent page's config can name the widget to render. Only the provider and public site key
// leave it.
func WithConsentCaptcha(captcha func() *conf.CaptchaConfiguration) DepsOption {
	return func(d *Deps) { d.ConsentCaptcha = captcha }
}

// pushedAppMCP is this request's app MCP section as the last push wrote it, without the runtime
// switch: what the admin API reports the schema declares.
func (d *Deps) pushedAppMCP(req *http.Request) *proxy.AppMCP {
	if d == nil || d.ManifestFor == nil {
		return nil
	}
	if m := d.ManifestFor(req); m != nil {
		return m.MCPApp
	}
	return nil
}

// WithMCPSwitch replaces where the app MCP's runtime switch is kept.
func WithMCPSwitch(store apiconfig.MCPSwitchStore) DepsOption {
	return func(d *Deps) { d.MCPSwitch = store }
}

// WithInvalidation gives the response cache a way to learn that a table changed. A nil tracker leaves
// it without one, which is not the same as one that never reports a change: the cache bypasses.
func WithInvalidation(t *tablefeed.Tracker) DepsOption {
	return func(d *Deps) {
		if t != nil {
			d.Invalidation = t
		}
	}
}

// WithRowCacheSync routes the allowlist PATCH's reconcile through fn.
func WithRowCacheSync(fn admin.RowCacheSync) DepsOption {
	return func(d *Deps) { d.RowCacheSync = fn }
}

// WithRowCacheReconcile serves POST /admin/v1/cache/rowcache/reconcile with fn.
func WithRowCacheReconcile(fn func(context.Context) (rowcache.Outcome, error)) DepsOption {
	return func(d *Deps) { d.RowCacheReconcile = fn }
}

// WithTxWrite gives the app MCP routes the executor of their transaction path in place of the one built
// from the data pool.
func WithTxWrite(e *txwrite.Executor) DepsOption {
	return func(d *Deps) { d.TxWrite = e }
}
