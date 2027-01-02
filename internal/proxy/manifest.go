package proxy

import (
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/filestamp"
	"github.com/supatype/server/internal/integrations/spec"
	schedspec "github.com/supatype/server/internal/schedules/spec"
)

// RouteManifest describes the active upstream services for this project.
// It is written by `supatype push` (engine generate --manifest-out) and read
// by supatype-server on startup and on SIGHUP / file change.
type RouteManifest struct {
	// Schema is the Postgres schema name (default: "public").
	Schema string `json:"schema"`

	// PostgRESTURL overrides SUPATYPE_POSTGREST_URL when set.
	PostgRESTURL string `json:"postgrest_url,omitempty"`

	// GraphQLURL overrides SUPATYPE_GRAPHQL_URL when set.
	GraphQLURL string `json:"graphql_url,omitempty"`

	// StorageURL overrides SUPATYPE_STORAGE_URL when set.
	StorageURL string `json:"storage_url,omitempty"`

	// AppMode overrides SUPATYPE_APP_MODE when set ("none"|"static"|"proxy").
	AppMode string `json:"app_mode,omitempty"`

	// AppStaticDir overrides SUPATYPE_APP_STATIC_DIR when set.
	AppStaticDir string `json:"app_static_dir,omitempty"`

	// AppUpstream overrides SUPATYPE_APP_UPSTREAM when set.
	AppUpstream string `json:"app_upstream,omitempty"`

	// ViteDevURL overrides SUPATYPE_VITE_DEV_URL when set (dev HMR at /_vite/*).
	ViteDevURL string `json:"vite_dev_url,omitempty"`

	// Services switches upstream services on and off by name (ServiceRealtime, ServiceStorage, ServiceGraphQL,
	// ServiceFunctions), read per request. A service it says nothing about keeps the server's start
	// value. The legacy realtime_enabled and functions_enabled keys are read into it (UnmarshalJSON).
	Services map[string]ServiceSwitch `json:"services,omitempty"`

	// RealtimeURL overrides SUPATYPE_REALTIME_URL when set (internal realtime service base URL).
	RealtimeURL string `json:"realtime_url,omitempty"`

	// FunctionsWorkerURL is the per-project worker base URL (Pro+ / self-host).
	FunctionsWorkerURL string `json:"functions_worker_url,omitempty"`

	// FunctionWorkerURLs maps function name → worker base URL (free-tier per-function pool).
	FunctionWorkerURLs map[string]string `json:"function_worker_urls,omitempty"`

	// CorsAllowedOrigins lists allowed browser Origin values (exact match).
	// Merged from the keyspace tenant config / manifest in managed mode; may be
	// combined with SUPATYPE_CORS_ALLOW_ORIGINS on the server.
	CorsAllowedOrigins []string `json:"cors_allowed_origins,omitempty"`

	// FrameAncestors lists the origins the project lets show its static site in a frame, besides the
	// ones always allowed (see config.SiteFrameAncestors). Read per request.
	FrameAncestors []string `json:"frame_ancestors,omitempty"`

	// SiteCredit puts the "Proudly built with Supatype" line on the pages of the hosted static site.
	// The control plane sets it; nil or false means no line. Read per request.
	SiteCredit *bool `json:"site_credit,omitempty"`

	// FunctionCORS replaces or hands over CORS for single functions. See FunctionCORSMap. A server from
	// before it ignores the unknown key and applies the project's list everywhere.
	FunctionCORS FunctionCORSMap `json:"function_cors,omitempty"`

	// StaticCacheHTML overrides Cache-Control for HTML responses and SPA fallback (default no-cache).
	StaticCacheHTML string `json:"static_cache_html,omitempty"`

	// StaticCacheHashedAssets overrides Cache-Control for bundled/hashed asset paths (default immutable long cache).
	StaticCacheHashedAssets string `json:"static_cache_hashed_assets,omitempty"`

	// StaticCachePrefixes maps URL path prefix → Cache-Control (longest matching prefix wins).
	StaticCachePrefixes map[string]string `json:"static_cache_prefixes,omitempty"`

	// Hooks maps table name → lifecycle hooks, written by `supatype push`.
	//
	// Keyed by table because that is what a REST path carries; the model name never reaches the
	// wire. Absent for a project that declares none, which is the common case.
	Hooks map[string]TableHooks `json:"hooks,omitempty"`

	// Validators maps table name → per-field validators, written by `supatype push`.
	//
	// Separate from Hooks rather than an extra event inside it: a hook is keyed by lifecycle event
	// and a validator by column, and folding them into one map would mean a column named
	// "beforeChange" collided with an event.
	Validators map[string]TableValidators `json:"validators,omitempty"`

	// Cache maps table name → what the schema permits caching, written by `supatype push`.
	//
	// **A ceiling, not a setting.** The runtime may narrow any of it (lower a TTL, switch a table
	// off) and may never widen it. A table absent from this map cannot be cached by anyone, which
	// is the default and the reason absence is meaningful rather than merely empty.
	//
	// It arrives on the manifest rather than in the AST snapshot because the schema engine
	// re-serialises its own parsed struct when it writes that snapshot, and its platform
	// annotations know only `access` and `searchFields`, so an unrecognised key is dropped in
	// silence. Hooks above take this route for the same reason.
	Cache map[string]TableCache `json:"cache,omitempty"`

	// Tables maps table name → facts about the table itself, written by `supatype push`. See
	// TableMeta. A top-level map rather than keys inside Hooks: a released server reads every key
	// of a Hooks entry as an event, so extra keys there fail the whole load, while an unknown
	// top-level key is ignored.
	Tables map[string]TableMeta `json:"tables,omitempty"`

	// Models maps model name → a summary of the model (label, versions, fields), written by
	// `supatype push`. See ModelMeta. Its own map rather than more keys in Tables: Tables holds only
	// hooked tables and is keyed by table. A manifest from before it has none, which means "no
	// summary"; a server from before it ignores the unknown top-level key.
	Models map[string]ModelMeta `json:"models,omitempty"`

	// Site is the live static site deployment, written by the control plane when a deploy goes live
	// or is rolled back. The site syncer follows it. Nil means no site.
	Site *SiteRef `json:"site,omitempty"`

	// PublicEnv is the static site's public, non-secret values, served beside the API address and
	// anon key at /supatype-env.js and /supatype-env.json. `supatype push` writes them on a
	// self-hosted deployment, and the control plane publishes them for a managed one. Every visitor
	// can read them.
	PublicEnv map[string]string `json:"public_env,omitempty"`

	// MCPApp is what the app MCP exposes, written by `supatype push`. See AppMCP. Nil means off.
	MCPApp *AppMCP `json:"mcp_app,omitempty"`

	// Limits are the plan limits the control plane writes, read on every request so a plan change
	// takes effect without a restart. Nil means none, which is today's behaviour. See RouteLimits.
	Limits *RouteLimits `json:"limits,omitempty"`

	// Integrations maps integration name → its compiled definition (how an outside service signs
	// users in, sends events and is called), written by `supatype push`. Secrets are only ever named
	// here, as environment variable names; a value never travels in a manifest.
	//
	// The three integration maps travel beside the schema for the reason Hooks does: the schema engine
	// drops annotations it does not know. A server from before them ignores the unknown keys.
	Integrations map[string]spec.Integration `json:"integrations,omitempty"`

	// Sources maps table name → the model's link to an integration (how events and listings become
	// rows), written by `supatype push`.
	Sources map[string]spec.Source `json:"sources,omitempty"`

	// Erasure maps table name → the columns holding personal data, written by `supatype push`.
	Erasure map[string]spec.Erasure `json:"erasure,omitempty"`

	// Schedules maps job name → the timed job the server runs: a function to call and an `every`
	// interval or a cron expression, written by `supatype push` from `schedules` in the project
	// config. The server keeps the clock (internal/schedules). A manifest without the key has no jobs.
	Schedules map[string]schedspec.Schedule `json:"schedules,omitempty"`

	// Webhooks maps table name → webhook name → the schema-declared outbound webhook, written by
	// `supatype push` from a model's `webhooks` block. A manifest without the key has none.
	Webhooks Webhooks `json:"webhooks,omitempty"`

	// Emails maps table name → email name → the declared email, written by `supatype push` from the
	// project's `emails` block. Absent or empty means no emails.
	Emails Emails `json:"emails,omitempty"`

	// SiteRebuild maps table name -> what a committed change on it does to the project's static sites,
	// written by `supatype push` from each model's `site` option. An absent or empty map means no model
	// rebuilds. A server from before it ignores the unknown key.
	SiteRebuild map[string]TableSiteRebuild `json:"site_rebuild,omitempty"`

	// SiteRebuildTarget is where a rebuild request goes (the user's CI or a webhook), written by
	// `supatype push`. It names secrets and never carries one. Nil means no target.
	SiteRebuildTarget *SiteRebuildTarget `json:"site_rebuild_target,omitempty"`

	// RevokedAPIKeyIDs are the api_key_id claim values the gateway refuses. Cloud writes them from
	// cloud.api_keys.revoked_at; absent means none.
	RevokedAPIKeyIDs []string `json:"revoked_api_key_ids,omitempty"`
}

// SiteRef names the deployment a project's site is served from. Token is the bearer the gateway
// presents to the control plane to download exactly this deployment for this tenant.
type SiteRef struct {
	DeploymentID string `json:"deployment_id"`
	Version      string `json:"version"`
	SPA          bool   `json:"spa"`
	FilesSHA256  string `json:"files_sha256"`
	Token        string `json:"token"`
	// MaxBytes is the plan's byte cap for the site, which the syncer refuses a deployment over. Zero
	// means the pointer carries none and the syncer's own fallback applies.
	MaxBytes int64 `json:"max_bytes,omitempty"`
	// RebuildID is the content rebuild request this deployment answers, when a rebuild asked for it.
	// The gateway marks that request deployed once it serves this version. A rollback carries none.
	RebuildID string `json:"rebuild_id,omitempty"`
}

// TableCache is what one table's schema permits. See RouteManifest.Cache.
//
// Every field is a pointer so that "the schema said nothing" and "the schema said false" stay
// distinguishable. They are different instructions: silence leaves the decision to the runtime
// default, and an explicit false is a hard opt-out that no runtime edit may undo. Collapsed into a
// bare bool they would be the same value, and the opt-out would quietly become a suggestion.
type TableCache struct {
	// Enabled permits the response cache. Without it nothing else here applies.
	Enabled *bool `json:"enabled,omitempty"`

	// MaxTTL caps how long a response may be held, in seconds. The effective TTL is the smallest
	// of this, the project's cache_max_ttl, and the client's max-age. Every writer may only
	// shorten it.
	MaxTTL *int `json:"maxTtl,omitempty"`

	// Public permits one entry shared across callers instead of per-user keys.
	//
	// `supatype push` refuses this on a table whose read rule varies by caller, which is where the
	// check belongs: the model has the rule and the setting in one object. The server still makes
	// its own runtime decision from the access rules; this only says the schema allows it.
	Public *bool `json:"public,omitempty"`

	// Rows permits the Mode B row cache on primary-key reads.
	//
	// Declaration-only: unlike the rest of this struct there is no runtime switch that turns it on.
	// The row cache is eventual with a bound rather than read-your-writes, and whether a table
	// tolerates that is a design-time invariant its author knows and an operator does not.
	Rows *bool `json:"rows,omitempty"`
}

// TableValidators is one table's per-field validators, keyed by **column** name.
type TableValidators map[string]HookConfig

// TableHooks is one table's lifecycle hooks, keyed by event
// ("beforeChange", "afterChange", "beforeDelete", "afterDelete").
type TableHooks map[string]HookConfig

// HookConfig is one hook: the edge function to call and how to treat its silence.
type HookConfig struct {
	// Function is the function name, as discovered by the worker (its directory name).
	Function string `json:"function"`

	// TimeoutMs abandons the hook after this long. The CLI fills a default well below the
	// edge-function ceiling, so a hung hook fails fast instead of holding an invocation slot.
	TimeoutMs int `json:"timeout,omitempty"`

	// OnUnavailable is what a hook that does not *answer* means: a timeout, a connection failure,
	// a 5xx, an unparseable body. "reject" fails the write, "log" allows it.
	//
	// Deliberately not consulted for a 4xx: that is the hook working correctly and saying no, and it
	// reaches the caller as the status the hook chose. Collapsing the two would mean either a broken
	// hook silently passing writes it was meant to check, or a considered rejection reading as an
	// outage.
	OnUnavailable string `json:"onUnavailable,omitempty"`

	// RowsPerCall is the most rows one call of an after hook carries. A save with more is sent in
	// several calls. Zero means the listener's default, and other hooks ignore it.
	RowsPerCall int `json:"rowsPerCall,omitempty"`

	// WaitForLargeSaves is false for an after hook whose later saves may be sent while a large save of
	// the same table is still on its way. Nil means they wait, and other hooks ignore it.
	WaitForLargeSaves *bool `json:"waitForLargeSaves,omitempty"`
}

// Load reads and parses the manifest at path.
// Returns an empty manifest (not an error) if the file does not exist yet.
// That is normal on first run before `supatype push` has been called.
func Load(path string) (*RouteManifest, error) {
	data, err := readFileUnderParent(path)
	if os.IsNotExist(err) {
		return &RouteManifest{Schema: "public"}, nil
	}
	if err != nil {
		return nil, err
	}
	var m RouteManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m.Schema == "" {
		m.Schema = "public"
	}
	return &m, nil
}

func readFileUnderParent(path string) ([]byte, error) {
	dir, name := filepath.Split(filepath.Clean(path))
	if dir == "" {
		dir = "."
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = root.Close()
	}()

	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = f.Close()
	}()
	return io.ReadAll(f)
}

// ParseRouteManifestJSON unmarshals JSON bytes into a RouteManifest (the same
// shape as manifest.json).
//
// It does not apply the public-schema default, because the only caller is the
// managed overlay: a tenant manifest that says nothing about the schema must
// leave the layer below it alone. Defaulting here made every overlay claim
// "public", so a tenant whose config set another schema had it silently reset
// the moment it also had a manifest override, and every REST request then went
// to the wrong schema. Load applies the default for the file, which is a whole
// manifest rather than a layer.
func ParseRouteManifestJSON(data []byte) (*RouteManifest, error) {
	var m RouteManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// CloneRouteManifest returns a copy with schema default applied.
func CloneRouteManifest(m *RouteManifest) *RouteManifest {
	if m == nil {
		return &RouteManifest{Schema: "public"}
	}
	cm := *m
	if cm.Schema == "" {
		cm.Schema = "public"
	}
	if m.Site != nil {
		site := *m.Site
		cm.Site = &site
	}
	if len(m.PublicEnv) > 0 {
		cm.PublicEnv = maps.Clone(m.PublicEnv)
	}
	// Deep-copied like every other map here. A shared hook map would let one tenant's reload mutate
	// what another tenant's in-flight request is reading.
	if len(m.Hooks) > 0 {
		cm.Hooks = make(map[string]TableHooks, len(m.Hooks))
		for table, events := range m.Hooks {
			copied := make(TableHooks, len(events))
			for event, cfg := range events {
				copied[event] = cfg
			}
			cm.Hooks[table] = copied
		}
	}
	if len(m.Cache) > 0 {
		// Copied for the same reason as the maps around it. The struct's own fields are pointers,
		// but they are never written through after a load, only read, so copying the map is
		// enough to keep one tenant's reload away from another's in-flight request.
		cm.Cache = make(map[string]TableCache, len(m.Cache))
		for table, c := range m.Cache {
			cm.Cache[table] = c
		}
	}
	if len(m.Validators) > 0 {
		cm.Validators = make(map[string]TableValidators, len(m.Validators))
		for table, fields := range m.Validators {
			copied := make(TableValidators, len(fields))
			for field, cfg := range fields {
				copied[field] = cfg
			}
			cm.Validators[table] = copied
		}
	}
	if len(m.StaticCachePrefixes) > 0 {
		cm.StaticCachePrefixes = make(map[string]string, len(m.StaticCachePrefixes))
		for k, v := range m.StaticCachePrefixes {
			cm.StaticCachePrefixes[k] = v
		}
	}
	cm.Tables = cloneTables(m.Tables)
	cm.Models = cloneModels(m.Models)
	cm.MCPApp = cloneAppMCP(m.MCPApp)
	cm.Limits = cloneLimits(m.Limits)
	cm.Integrations = spec.CloneIntegrations(m.Integrations)
	cm.Sources = spec.CloneSources(m.Sources)
	cm.Erasure = spec.CloneErasures(m.Erasure)
	cm.Schedules = schedspec.CloneSchedules(m.Schedules)
	cm.SiteRebuild = cloneSiteRebuild(m.SiteRebuild)
	cm.SiteRebuildTarget = cloneSiteRebuildTarget(m.SiteRebuildTarget)
	cm.Webhooks = CloneWebhooks(m.Webhooks)
	cm.Emails = CloneEmails(m.Emails)
	cm.FunctionCORS = maps.Clone(m.FunctionCORS)
	// A copy, so one tenant's reload cannot write into another's.
	cm.Services = maps.Clone(m.Services)
	cm.FrameAncestors = slices.Clone(m.FrameAncestors)
	cm.SiteCredit = cloneBool(m.SiteCredit)
	cm.RevokedAPIKeyIDs = slices.Clone(m.RevokedAPIKeyIDs)
	return &cm
}

func cloneBool(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}

// MergeRouteManifest copies non-empty string fields, and the service switches it sets, from overlay onto base (mutates base).
// Used when applying tenant:{ref}:manifest over lower-priority layers.
func MergeRouteManifest(base, overlay *RouteManifest) {
	if base == nil || overlay == nil {
		return
	}
	if overlay.Schema != "" {
		base.Schema = overlay.Schema
	}
	if overlay.PostgRESTURL != "" {
		base.PostgRESTURL = overlay.PostgRESTURL
	}
	if overlay.GraphQLURL != "" {
		base.GraphQLURL = overlay.GraphQLURL
	}
	if overlay.StorageURL != "" {
		base.StorageURL = overlay.StorageURL
	}
	if overlay.AppMode != "" {
		base.AppMode = overlay.AppMode
	}
	if overlay.AppStaticDir != "" {
		base.AppStaticDir = overlay.AppStaticDir
	}
	if overlay.AppUpstream != "" {
		base.AppUpstream = overlay.AppUpstream
	}
	if overlay.ViteDevURL != "" {
		base.ViteDevURL = overlay.ViteDevURL
	}
	mergeServices(base, overlay)
	if overlay.RealtimeURL != "" {
		base.RealtimeURL = overlay.RealtimeURL
	}
	if overlay.FunctionsWorkerURL != "" {
		base.FunctionsWorkerURL = overlay.FunctionsWorkerURL
	}
	if len(overlay.FunctionWorkerURLs) > 0 {
		if base.FunctionWorkerURLs == nil {
			base.FunctionWorkerURLs = make(map[string]string)
		}
		for k, v := range overlay.FunctionWorkerURLs {
			if v != "" {
				base.FunctionWorkerURLs[k] = v
			}
		}
	}
	if len(overlay.CorsAllowedOrigins) > 0 {
		base.CorsAllowedOrigins = append([]string(nil), overlay.CorsAllowedOrigins...)
	}
	// Replaced wholesale, an empty list included: an origin taken off the list must stop framing the site.
	if overlay.FrameAncestors != nil {
		base.FrameAncestors = slices.Clone(overlay.FrameAncestors)
	}
	if overlay.SiteCredit != nil {
		base.SiteCredit = cloneBool(overlay.SiteCredit)
	}
	if overlay.Site != nil {
		site := *overlay.Site
		base.Site = &site
	}
	if len(overlay.PublicEnv) > 0 {
		base.PublicEnv = maps.Clone(overlay.PublicEnv)
	}
	if overlay.StaticCacheHTML != "" {
		base.StaticCacheHTML = overlay.StaticCacheHTML
	}
	if overlay.StaticCacheHashedAssets != "" {
		base.StaticCacheHashedAssets = overlay.StaticCacheHashedAssets
	}
	if len(overlay.StaticCachePrefixes) > 0 {
		if base.StaticCachePrefixes == nil {
			base.StaticCachePrefixes = make(map[string]string)
		}
		for k, v := range overlay.StaticCachePrefixes {
			base.StaticCachePrefixes[k] = v
		}
	}
	// Replaced wholesale rather than merged per table. A hook removed from the schema must stop
	// firing, and a per-key merge would keep calling it. The overlay is the current truth about
	// which hooks exist.
	if overlay.Hooks != nil {
		base.Hooks = overlay.Hooks
	}
	// Validators, on the same terms as Hooks above, and missing until now. So on a managed pod,
	// where the overlay is `tenant:{ref}:manifest` and carries what `supatype push` wrote, a
	// schema's validators never took effect at all. Both maps come from the same push for the same
	// reason; one was honoured and the other silently discarded, which is the quiet half: the
	// schema says the field is checked, nothing errors anywhere, and the write succeeds.
	if overlay.Validators != nil {
		base.Validators = overlay.Validators
	}
	// Wholesale for the same reason, and more sharply: Cache is a ceiling. A table dropped from the
	// schema's declaration must stop being cacheable at once, and a per-table merge would leave the
	// old permission standing, which is the one direction the ceiling is not allowed to drift.
	if overlay.Cache != nil {
		base.Cache = overlay.Cache
	}
	mergeTables(base, overlay)
	mergeModels(base, overlay)
	mergeAppMCP(base, overlay)
	mergeIntegrations(base, overlay)
	mergeSchedules(base, overlay)
	mergeSiteRebuild(base, overlay)
	mergeWebhooks(base, overlay)
	mergeEmails(base, overlay)
	mergeFunctionCORS(base, overlay)
	// Wholesale: a limit the control plane dropped has to stop applying, which a per-field merge
	// would not do.
	if overlay.Limits != nil {
		base.Limits = cloneLimits(overlay.Limits)
	}
	if overlay.RevokedAPIKeyIDs != nil {
		base.RevokedAPIKeyIDs = slices.Clone(overlay.RevokedAPIKeyIDs)
	}
}

// newWatcher is the fsnotify constructor, indirected so the failure to create
// one (which needs an exhausted inotify budget to provoke) can be exercised.
var newWatcher = fsnotify.NewWatcher

// manifestPollInterval is the backstop cadence for noticing a change the OS
// never reported.
//
// fsnotify does not deliver for a host write through a Docker bind mount, which
// is how every self-host stack on Docker Desktop runs. Verified on a live stack:
// rewriting the manifest on the host updated the file's mtime inside the
// container and produced no event at all. So `supatype push` rewrote the hook
// map, the validator map and the cache ceiling, and the server went on serving
// the previous ones until somebody restarted it.
//
// Two seconds, weighed against what it costs: one stat of one file. The
// alternative is a developer editing a hook, pushing, and watching nothing
// happen with nothing anywhere to explain it.
const manifestPollInterval = 2 * time.Second

// FileStamp identifies a version of the manifest file without reading it. The
// zero value stands for a file that did not exist.
type FileStamp = filestamp.Stamp

// LoadStamped is Load plus the stamp of the version it read, for handing to
// Watch so the watch starts from what is live rather than from the file as it
// is by the time Watch runs.
//
// The stamp is taken before the read. A write landing between the two leaves
// newer content behind an older stamp, which the poll then applies once more:
// harmless. Taken after the read, the same write would be stamped as loaded
// and never applied.
func LoadStamped(path string) (*RouteManifest, FileStamp, error) {
	stamp, _ := filestamp.Of(path)
	m, err := Load(path)
	return m, stamp, err
}

// dedupe guards fn with the content last handed to it, so the event path and
// the poll path cannot both apply the same version of the manifest.
//
// Applying twice would be harmless but not free: each apply flushes the tenant
// manifest cache and logs a reload, so a platform where both paths work would
// log every push twice and invite exactly the wrong conclusion about which one
// is doing the work.
//
// The guard compares content, not the file's stamp. A stamp taken here
// describes the file as it is now, which can already be a newer push than the
// content being applied; recording it would turn that newer content away when
// it arrived and keep the stale manifest live. The lock is held across fn so
// the two paths never apply at the same time.
//
// Identical content is only skipped within window of the last apply, which
// covers the two paths reporting one push. A deliberate re-push after that is
// applied again, so it still retries a keyspace merge that failed last time.
func dedupe(fn func(*RouteManifest), window time.Duration) func(*RouteManifest) {
	var mu sync.Mutex
	var last *RouteManifest
	var lastAt time.Time
	return func(m *RouteManifest) {
		mu.Lock()
		defer mu.Unlock()
		if last != nil && time.Since(lastAt) < window && reflect.DeepEqual(last, m) {
			return
		}
		last, lastAt = m, time.Now()
		fn(m)
	}
}

// pollLoop reloads the manifest when its stamp moves off last, until done is
// closed.
//
// last is the stamp of the version the caller already has live, taken when it
// was loaded. Seeding from the file as it is when polling starts instead would
// take any write since that load as the baseline, and the server would serve
// the stale manifest until the file changed again.
//
// A nil done runs for the life of the process, which is what Watch passes; the
// channel exists so a test can stop it rather than leak a ticker per case.
func pollLoop(path string, interval time.Duration, fn func(*RouteManifest), done <-chan struct{}, last FileStamp) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}

		s, err := filestamp.Of(path)
		if err != nil || s.Same(last) {
			continue
		}
		m, err := Load(path)
		if err != nil {
			// Half-written, the ordinary case: an editor or a deploy writes in
			// two syscalls. The stamp is deliberately not recorded, so the next
			// tick retries rather than accepting a broken read as current.
			continue
		}
		last = s
		fn(m)
	}
}

// Watch calls fn whenever the manifest file at path changes.
//
// Two independent paths, because one of them does not work everywhere: fsnotify
// for latency where the OS reports writes, and a poll as the backstop where it
// does not. The returned error is fsnotify's alone; polling is running either
// way, so a watch is never wholly absent.
//
// loaded is the stamp LoadStamped returned for the manifest now live. The poll
// measures change from it, so a write that lands between that load and this
// call, before fsnotify is watching, is still applied.
func Watch(path string, loaded FileStamp, fn func(*RouteManifest)) error {
	guarded := dedupe(fn, 2*manifestPollInterval)
	go pollLoop(path, manifestPollInterval, guarded, nil, loaded)

	watcher, err := newWatcher()
	if err != nil {
		return err
	}

	if err := watcher.Add(path); err != nil {
		// Whether the close also fails is not actionable and not the failure
		// worth reporting: the caller is already being told the watch could not
		// be set up.
		_ = watcher.Close()
		return err
	}

	go func() {
		defer watcher.Close() //nolint:errcheck
		watchLoop(watcher.Events, watcher.Errors, path, guarded)
	}()
	return nil
}

// watchLoop reloads the manifest on every write, until both channels close.
//
// Separated from Watch so it can be driven directly: the interesting cases are
// a reload that fails to parse and a watcher that reports an error, and neither
// can be arranged reliably through a real filesystem.
func watchLoop(events <-chan fsnotify.Event, errs <-chan error, path string, fn func(*RouteManifest)) {
	for events != nil || errs != nil {
		select {
		case event, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if !event.Has(fsnotify.Write) && !event.Has(fsnotify.Create) {
				continue
			}
			m, err := Load(path)
			if err != nil {
				// A half-written file is the ordinary case here: an editor or a
				// deploy writes in two syscalls and the first event catches it
				// mid-write. Keep serving what is already loaded and wait for the
				// event that completes it.
				logrus.WithError(err).Warn("manifest reload failed")
				continue
			}
			fn(m)
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			logrus.WithError(err).Warn("manifest watcher error")
		}
	}
}
