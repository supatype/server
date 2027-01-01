package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/admin"
	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/corsorigins"
	"github.com/supatype/server/internal/customhost"
	"github.com/supatype/server/internal/draftinsert"
	"github.com/supatype/server/internal/maskedfields"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/objstore"
	"github.com/supatype/server/internal/platformproxy"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/publicenv"
	"github.com/supatype/server/internal/readonly"
	"github.com/supatype/server/internal/restcache"
	"github.com/supatype/server/internal/serviceswitch"
	"github.com/supatype/server/internal/sqlrunner"
	"github.com/supatype/server/internal/static"
	"github.com/supatype/server/internal/studioauth"
	"github.com/supatype/server/internal/utilities"
)

// One builder per mounted service. Each returns the handler for its route and
// nothing else: no mounting, no ordering, no logging of its own.

// itoa keeps the header-building code free of strconv noise.
func itoa(n int) string { return strconv.Itoa(n) }

// upstreamOpts are the proxy options every mount uses, with the shared
// round-trip cap that stops a wedged upstream hanging requests indefinitely.
func upstreamOpts(opts ...func(*proxy.ProxyOpts)) proxy.ProxyOpts {
	o := proxy.ProxyOpts{RequestTimeout: defaultUpstreamHTTPTimeout}
	for _, apply := range opts {
		apply(&o)
	}
	return o
}

// upstreamProxy is the proxy for this server's own services.
func upstreamProxy(u *url.URL, opts ...func(*proxy.ProxyOpts)) http.Handler {
	return proxy.New(u, upstreamOpts(opts...))
}

// devServerProxy is the proxy for a developer's app server, which also
// carries its WebSocket upgrades and names the server localhost.
func devServerProxy(u *url.URL) http.Handler {
	return proxy.DevServerProxy(u, upstreamOpts())
}

// withReadOnlyRefusal makes an upstream PostgREST's read-only refusal (25006) the plan limit answer, for
// every mount that writes through PostgREST (REST and GraphQL).
// Only a Cloud server applies it: a self-hosted one has no allowance to name.
func withReadOnlyRefusal(cfg *config.Config) func(*proxy.ProxyOpts) {
	return func(o *proxy.ProxyOpts) {
		if cfg.IsManaged() {
			o.ModifyResponse = readonly.RewriteResponse
		}
	}
}

// withHeaders adds request headers to an upstream proxy.
func withHeaders(fn func(*http.Request) map[string]string) func(*proxy.ProxyOpts) {
	return func(o *proxy.ProxyOpts) { o.HeaderFunc = fn }
}

// badGateway is the answer when an upstream cannot be worked out at all.
func badGateway(w http.ResponseWriter, message string) {
	http.Error(w, message, http.StatusBadGateway)
}

func buildAdminAPI(d *Deps) http.Handler {
	return admin.Handler(admin.Deps{
		Store:             d.APIStore,
		Config:            d.Config,
		Cache:             d.Cache,
		Platform:          d.PlatformCache,
		Stats:             d.CacheStats,
		Monitor:           d.KeyspaceMonitor(),
		Declared:          d.DeclaredCache,
		Site:              d.SiteSettings,
		MCPSwitch:         d.MCPSwitch,
		MCPApp:            d.pushedAppMCP,
		RowCacheReconcile: d.RowCacheReconcile,
		RowCacheSync:      d.RowCacheSync,
		// Read when asked, since the listener is supplied by option after the handler is built.
		HookDeadLetters: func() *changelog.DeadLetters { return d.AfterHookListener.DeadLetters() },
	})
}

// DeclaredCache is what this request's tenant schema permits caching, from its route manifest.
//
// Resolved per request rather than captured at mount time: a multi-tenant pod resolves its
// manifest per request, and one map read once would hand every tenant the first one's ceiling.
//
// A nil manifest yields nil, which the admin API reads as "nothing is permitted" rather than "no
// constraint". That is the safe direction: treating an absent declaration as permission would
// turn a manifest written before this field existed into an open door.
func (d *Deps) DeclaredCache(req *http.Request) map[string]proxy.TableCache {
	if d == nil || d.ManifestFor == nil {
		return nil
	}
	m := d.ManifestFor(req)
	if m == nil {
		return nil
	}
	return m.Cache
}

// SiteSettings is what the app mount serves for this request: the manifest over the config, the
// lookups buildApp mounts on, so the admin site status describes the mount that is actually there.
func (d *Deps) SiteSettings(req *http.Request) admin.SiteSettings {
	var m *proxy.RouteManifest
	if d.ManifestFor != nil {
		m = d.ManifestFor(req)
	}
	return admin.SiteSettings{
		Mode:                  AppMode(m, d.Config),
		StaticDir:             AppStaticDir(m, d.Config),
		Upstream:              AppUpstream(m, d.Config),
		SPAFallback:           d.Config.AppSPAFallback,
		SPAFallbackFromConfig: d.Config.AppSPAFallbackFromConfig,
		Cache:                 staticCacheOpts(d.Config, m).Effective(),
	}
}

func buildMetadata(d *Deps) http.Handler   { return sqlrunner.MetadataHandler(d.Config, d.AdminPool) }
func buildIntrospect(d *Deps) http.Handler { return sqlrunner.IntrospectHandler(d.Config, d.AdminPool) }

// The SQ2 admin operations run on the superuser admin pool, not the editor pool:
// enabling an extension, and RLS or policy changes on auth and storage.
func buildStudioExtensions(d *Deps) http.Handler {
	return sqlrunner.ExtensionHandler(d.Config, d.AdminPool)
}
func buildStudioRLS(d *Deps) http.Handler      { return sqlrunner.RLSHandler(d.Config, d.AdminPool) }
func buildStudioPolicies(d *Deps) http.Handler { return sqlrunner.PolicyHandler(d.Config, d.AdminPool) }

func buildSQLRunner(d *Deps) http.Handler {
	return sqlrunner.Handler(d.Config, d.EditorPool)
}

func buildStudioMembers(d *Deps) http.Handler { return studioauth.MembersAPI(d.Studio) }

func buildPreviewLinks(d *Deps) http.Handler { return studioauth.PreviewAPI(d.Studio) }

// buildCORSOrigins serves what the CORS layer enforces, from the same policy it reads.
func buildCORSOrigins(d *Deps) http.Handler {
	return corsorigins.API(corsorigins.APIConfig{
		Policy:    d.CORS,
		Mode:      d.Config.Mode,
		Extra:     func(req *http.Request) []string { return modes.ManifestOrigins(d.ManifestFor, req) },
		Authorize: studioauth.CORSAccess(d.Studio),
	})
}
func buildPreviewResolve(d *Deps) http.Handler { return studioauth.PreviewResolveAPI(d.Studio) }
func buildStudioVerify(d *Deps) http.Handler   { return studioauth.VerifyHandler(d.Studio) }
func buildStudioSchema(d *Deps) http.Handler   { return studioauth.SchemaHandler(d.Studio) }
func buildStudioSession(d *Deps) http.Handler  { return studioauth.SessionHandler(d.Studio) }
func buildStudioModels(d *Deps) http.Handler {
	return studioauth.ModelsHandler(d.Studio, d.ManifestFor)
}

// buildStudioProxy fronts every other service on this router, which is why it
// needs the router itself.
func buildStudioProxy(d *Deps) http.Handler {
	cfg := d.Studio
	cfg.Manifest = d.ManifestFor
	return studioauth.ProxyHandler(d.Router, cfg)
}

// buildStudioConfig serves the engine's generated admin config to Studio.
func buildStudioConfig(d *Deps) http.Handler {
	inner := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := studioauth.ResolveAdminConfig(req.Context(), d.storedAdminConfig(), d.Config.AdminConfigPath)
		if err != nil {
			if os.IsNotExist(err) {
				studioauth.WriteErrorBody(w, http.StatusNotFound, "schema not pushed yet")
				return
			}
			studioauth.WriteErrorBody(w, http.StatusInternalServerError, "failed to read admin config")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(studioauth.AdminConfigWithSiteURL(body, d.SiteURL))
	})
	return studioauth.RequireAdmin(d.Studio, inner)
}

// buildREST is the PostgREST mount.
//
// The layering is deliberate and each layer is where it is for a reason. The
// masked-field header sits outside the response cache so it is present on hits
// as well as misses, which is safe because it describes the schema's
// restrictions and not one caller's verdicts. Model hooks sit inside the cache
// and immediately outside the proxy: a cached read never reaches them, and a
// write reaches them before PostgREST sees it, which is the only place a hook
// can still reject or rewrite one.
func buildREST(d *Deps) http.Handler {
	// Outermost, beside the masked-fields header: both describe the schema rather than the
	// caller, and a refused insert is never cached, so where the cache sits does not matter.
	return d.appMCP().markFunctionRuns(draftinsert.Middleware(d.DraftTables, maskedfields.Middleware(d.MaskedFields,
		restcache.Middleware(
			restcache.Deps{
				Store:          d.APIStore,
				Cache:          d.Cache,
				Tenants:        d.PlatformCache,
				Config:         d.Config,
				SchemaFor:      d.RestSchema,
				MaxRowsFor:     d.RestMaxRows,
				IdentityScoped: d.IdentityScopedTables,
				Declared:       d.DeclaredCache,
				Stats:          d.CacheStats,
				Invalidation:   d.Invalidation,
			},
			d.Hooks(dataInTurn(restProxyHandler(d))),
		),
	)))
}

// restProxyHandler forwards to PostgREST, telling it which schema to use and
// what row cap to apply.
func restProxyHandler(d *Deps) http.Handler {
	readOnlyRefusal := withReadOnlyRefusal(d.Config)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if namesGraphQLProfile(req) {
			utilities.WriteJSON(w, http.StatusForbidden, map[string]string{
				"message": "GraphQL is served at /graphql/v1, not through the REST endpoint",
			})
			return
		}
		u, err := url.Parse(PostgRESTUpstream(d.ManifestFor(req), d.Config))
		if err != nil {
			badGateway(w, "bad gateway")
			return
		}
		upstreamProxy(u, withHeaders(func(req *http.Request) map[string]string {
			headers := map[string]string{"X-Pg-Schema": d.RestSchema(req)}
			if maxRows := d.RestMaxRows(req); maxRows != "" {
				headers["Prefer"] = fmt.Sprintf("max-rows=%s", maxRows)
			}
			return headers
		}), readOnlyRefusal, withWriteRuleAnswers()).ServeHTTP(w, req)
	})
}

// buildGraphQL answers /graphql/v1 by calling the graphql_public.graphql RPC on
// PostgREST, so the path is rewritten rather than forwarded.
//
// The caller's own Authorization and apikey go upstream unchanged, exactly as
// on the REST mount: pg_graphql runs inside Postgres as whichever role
// PostgREST assumes from that token, so the caller's RLS policies and column
// grants apply. The gateway never substitutes its service role key here; doing
// so ran every GraphQL query with row security bypassed, whoever sent it.
func buildGraphQL(d *Deps) http.Handler {
	readOnlyRefusal := withReadOnlyRefusal(d.Config)
	return d.appMCP().markFunctionRuns(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// Asked per request: the route manifest's services.graphql, when it says, else
		// SUPATYPE_GRAPHQL_DISABLED (serviceswitch).
		m := d.ManifestFor(req)
		start := serviceswitch.Start(d.Config, proxy.ServiceGraphQL)
		if !m.ServiceOn(proxy.ServiceGraphQL, start) {
			// Started on and off now: the project switched it off.
			graphQLUnavailable(w, serviceswitch.GraphQLOffByProject(d.Config, start))
			return
		}
		u, err := url.Parse(GraphQLUpstream(m, d.Config))
		if err != nil {
			badGateway(w, "bad gateway")
			return
		}
		limits := d.graphQLLimits(req)
		if !admitBody(w, req) || !checkGraphQLRequest(w, req, limits) {
			return
		}
		dataInTurn(upstreamProxy(u, readOnlyRefusal, graphQLRowCap(limits.MaxRows))).ServeHTTP(w, rewriteToGraphQLRPC(req))
	}))
}

// graphQLUnavailable answers /graphql/v1 where GraphQL is off: switched off by the project
// (`services.graphql: false`, which a hosted project's manifest carries), or a stack whose Postgres
// has no pg_graphql (native `supatype dev`). Forwarding there got an empty 502 or PostgREST's "could
// not find the function graphql_public.graphql", which read like a fault in the stack or the query.
// The message says which, since telling a hosted project to use the Docker provider is no help.
func graphQLUnavailable(w http.ResponseWriter, byProject bool) {
	message := "GraphQL is not available with the native provider; use the Docker provider for /graphql/v1."
	if byProject {
		message = "GraphQL is switched off for this project (services.graphql in supatype.config.ts)."
	}
	utilities.WriteJSON(w, http.StatusNotImplemented, map[string]string{
		"code":    "graphql_unavailable",
		"message": message,
	})
}

// storageUnavailable answers /storage/v1 on a stack whose storage service is not
// running. Falling back to the built-in object store there served every object
// with no read rules applied, so the gateway refuses instead and points at where
// that kind of stack shows why storage is down: the dev log or the compose log
// for a stack the developer runs, the dashboard for a managed (Cloud) project,
// which has neither.
func storageUnavailable(mode string) http.HandlerFunc {
	message := "The storage service is not running. Its log says why: the storage pane of supatype dev, or supatype self-host compose logs --service storage."
	if strings.TrimSpace(mode) == "managed" {
		message = "The storage service is not running for this project. Check its status in the dashboard."
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{
			"code":    "storage_unavailable",
			"message": message,
		})
	}
}

// namesGraphQLProfile reports whether the request asks the REST mount for the
// schema that only serves GraphQL.
func namesGraphQLProfile(req *http.Request) bool {
	for _, name := range []string{"Accept-Profile", "Content-Profile"} {
		for _, value := range req.Header.Values(name) {
			if strings.EqualFold(strings.TrimSpace(value), "graphql_public") {
				return true
			}
		}
	}
	return false
}

// rewriteToGraphQLRPC points a copy of the request at the RPC endpoint.
func rewriteToGraphQLRPC(req *http.Request) *http.Request {
	// Clone already deep-copies the URL, so copying it again, or handling a
	// nil one that net/http never hands a server handler, bought nothing.
	rpc := req.Clone(req.Context())
	rpc.URL.Path = "/rpc/graphql"
	rpc.URL.RawPath = ""
	if req.Method == http.MethodPost {
		// A query string on a POST is read by PostgREST besides the body, and a
		// columns parameter changes which argument it takes; the body is the call.
		rpc.URL.RawQuery = ""
	}
	rpc.Header.Set("Content-Profile", "graphql_public")
	// The row cap reads the response, which it cannot do if upstream compresses it for the caller.
	rpc.Header.Del("Accept-Encoding")
	return rpc
}

// buildStorage serves objects from disk when a local store is configured and
// opted in to, and otherwise proxies to the storage service. Switched off, it
// answers every request itself, ahead of both.
//
// Whether it is switched off is asked per request: the route manifest's
// services.storage, when it says, else SUPATYPE_STORAGE_DISABLED (serviceswitch). Read once at
// start, `supatype dev` had to stop a storage service that had not answered by
// its deadline, as nothing could switch it on later (0.9.2 release test N-FF2).
func buildStorage(d *Deps) http.Handler {
	if !serviceswitch.Start(d.Config, proxy.ServiceStorage) {
		logrus.Info("mux: storage switched off at start; /storage/v1 answers 503 storage_unavailable until the route manifest switches it on")
	}
	unavailable := storageUnavailable(d.Config.Mode)
	serve := storageServer(d)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		m := d.ManifestFor(req)
		if !serviceswitch.On(m, d.Config, proxy.ServiceStorage) {
			unavailable(w, req)
			return
		}
		serve(w, req, m)
	})
}

// storageServer is what serves /storage/v1 while storage is switched on, given the request's
// manifest, which buildStorage has already looked up (a lock and a copy per tenant lookup).
func storageServer(d *Deps) func(http.ResponseWriter, *http.Request, *proxy.RouteManifest) {
	if d.Config.LocalStoreConfigured() {
		return localStorageServer(d)
	}
	logrus.Info("mux: Storage proxy mounted at /storage/v1")
	unreachable := whenUnreachable(storageUnavailable(d.Config.Mode))
	return func(w http.ResponseWriter, req *http.Request, m *proxy.RouteManifest) {
		storageURL := StorageUpstream(m, d.Config)
		if storageURL == "" {
			badGateway(w, "storage not configured")
			return
		}
		u, err := url.Parse(storageURL)
		if err != nil {
			badGateway(w, "bad gateway")
			return
		}
		upstreamProxy(u, unreachable).ServeHTTP(safeStorageWriter(w, req), req)
	}
}

// localStorageServer is the built-in object store. Deprecated and unsupported; not mounted by
// default. Prefer the storage service. When it is not mounted, every request is answered as
// storage being unavailable.
func localStorageServer(d *Deps) func(http.ResponseWriter, *http.Request, *proxy.RouteManifest) {
	logrus.WithField("path", d.Config.StoragePath).
		Warn("the built-in local filesystem store is deprecated and is not mounted by default; set STORAGE_ALLOW_LOCAL=1 to keep it, or use the storage service")
	if d.Config.LocalStoreRefused() {
		unavailable := storageUnavailable(d.Config.Mode)
		return func(w http.ResponseWriter, req *http.Request, _ *proxy.RouteManifest) { unavailable(w, req) }
	}
	local := objstore.HandlerWithPrevious(d.Config.StoragePath, d.Config.JWTSecret, d.Config.JWTSecretPrevious)
	return func(w http.ResponseWriter, req *http.Request, _ *proxy.RouteManifest) { local.ServeHTTP(w, req) }
}

// whenUnreachable answers a request whose upstream is not listening with unavailable. A storage
// service that crashed while `supatype dev` ran answered a bare 502 for as long as its supervisor
// kept retrying, where storage switched off says 503 storage_unavailable; down is down either way
// (0.9.2 release test round 2, R2-S1).
func whenUnreachable(unavailable http.HandlerFunc) func(*proxy.ProxyOpts) {
	return func(o *proxy.ProxyOpts) { o.Unreachable = unavailable }
}

func buildFunctionsAdmin(d *Deps) http.Handler {
	logrus.WithField("dir", d.Config.DenoFunctionsDir).
		Info("mux: Functions admin handler mounted at /admin/v1/functions")
	return functionsAdminAPI(d)
}

func buildFunctions(d *Deps) http.Handler {
	invoke := functionsInvocationProxy(d.Config, d.ManifestFor, d.Deno != nil)
	return guardQueueHandlers(d.Config.ServiceRoleKey, d.Schedules, invoke)
}

func buildRealtime(d *Deps) http.Handler {
	return realtimeInvocationProxy(d.Config, d.ManifestFor)
}

// buildPlatform fronts the self-host control plane. An unusable upstream skips
// the mount rather than stopping the process; the configured default always
// parses, so this only fires on a mistyped value.
func buildPlatform(d *Deps) http.Handler {
	handler, err := platformproxy.Handler(d.Config)
	if err != nil {
		logrus.WithError(err).Error("mux: Platform control plane proxy not mounted")
		return nil
	}
	return handler
}

// buildVite proxies Vite's HMR socket in dev mode. With no Vite URL configured
// it falls back to the app upstream, but only when that upstream is not already
// serving the catch-all, since proxying it twice would be pointless. Like the
// app proxy it names the dev server as localhost, since Vite 6.0.9 and later
// refuse any other Host, host.docker.internal included.
func buildVite(d *Deps) http.Handler {
	target := ViteDevURL(d.Baseline, d.Config)
	if target == "" && AppMode(d.Baseline, d.Config) != "proxy" {
		target = strings.TrimSpace(d.Config.AppUpstream)
	}
	if target == "" {
		return nil
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil
	}
	logrus.WithField("vite_dev_url", target).Info("mux: Vite HMR proxy mounted at /_vite")
	return devServerProxy(u)
}

// buildApp answers everything not claimed by a service above: nothing, a
// directory, or another server.
func buildApp(d *Deps) http.Handler {
	switch AppMode(d.Baseline, d.Config) {
	case "static":
		dir := AppStaticDir(d.Baseline, d.Config)
		if dir == "" {
			return nil
		}
		logrus.WithField("dir", dir).Info("mux: static app handler mounted")
		return static.SecurityHeaders(static.Handler(dir, d.Config.AppSPAFallback, staticCacheOpts(d.Config, d.Baseline)), siteFrameAncestors(d))

	case "proxy":
		upstream := AppUpstream(d.Baseline, d.Config)
		if upstream == "" {
			return nil
		}
		u, err := url.Parse(upstream)
		if err != nil {
			return nil
		}
		logrus.WithField("upstream", upstream).Info("mux: app proxy mounted")
		return devServerProxy(u)
	}
	return nil
}

// buildPublicEnv serves the deployment's public address and anon key: on a verified custom
// domain, that domain, which answers the whole API. Never the service role key: publicenv.Values has no
// field that could carry it.
func buildPublicEnv(d *Deps) http.Handler {
	domains := customhost.Origins(d.MCPHosts, d.APIExternalURL)
	return publicenv.HandlerWith(publicenv.Values{
		Enabled: d.Config.PublicEnv.On(),
		URL:     publicenv.PublicURL(d.Config.SupatypeURL, d.APIExternalURL),
		AnonKey: d.Config.AnonKey,
	}, d.publicValues, func(r *http.Request) string { return customhost.Origin(r, domains) })
}

// publicValues is the site's public values for this request, from its manifest. The manifest holds
// no service role key, and the only thing here that was ever a person's input is a value they typed
// to be read by every visitor.
func (d *Deps) publicValues(r *http.Request) map[string]string {
	if d.ManifestFor == nil {
		return nil
	}
	return d.ManifestFor(r).PublicEnv
}

// newHookCallback builds the previous() endpoint, which reads the rows a write
// is about to change: the caller's rule picks them, the service role reads
// them. See internal/modelhooks/previous.go for why and what the token pins.
func newHookCallback(d *Deps) *modelhooks.Callback {
	return modelhooks.NewCallback(modelhooks.CallbackOptions{
		RestBase:       func(req *http.Request) string { return PostgRESTUpstream(d.ManifestFor(req), d.Config) },
		SchemaFor:      d.RestSchema,
		ServiceRoleKey: d.Config.ServiceRoleKey,
		PrimaryKey: func(req *http.Request, table string) []string {
			return d.ManifestFor(req).PrimaryKey(table)
		},
	})
}

// newHookMiddleware runs a project's schema-declared hooks and validators.
func newHookMiddleware(d *Deps) func(http.Handler) http.Handler {
	return modelhooks.Middleware(newHookOptions(d))
}

// hookDispatcher is what every hook call leaves this server through. The worker refuses one not
// signed with its secret, so the two are set in one place.
func hookDispatcher(cfg *config.Config) *modelhooks.Dispatcher {
	return modelhooks.NewDispatcher(nil, cfg.JWTSecret).WithWorkerSecret(cfg.WorkerSecret)
}

// newHookOptions is what the REST middleware and the app MCP's transaction path are both built from, so
// the dispatcher, resolver, claims, callback and after rows are one set of rules.
func newHookOptions(d *Deps) modelhooks.Options {
	return modelhooks.Options{
		Dispatcher: hookDispatcher(d.Config),
		Hooks: func(req *http.Request) map[string]modelhooks.TableHooksView {
			m := d.ManifestFor(req)
			if m == nil {
				return nil
			}
			return modelhooks.ViewsFromManifest(m.Hooks)
		},
		Validators: func(req *http.Request) map[string]modelhooks.TableValidatorsView {
			m := d.ManifestFor(req)
			if m == nil {
				return nil
			}
			return modelhooks.ValidatorViewsFromManifest(m.Validators)
		},
		ResolveURL: func(req *http.Request, function string) (string, error) {
			// The request, not nil: a managed server reads the caller's tenant
			// from it, and the hook map already comes from that tenant's config.
			// Resolving the URL from the file manifest instead sent every hooked
			// write to whatever worker the platform happened to be configured
			// with, or to none, which is a 503 on every write to a hooked table.
			return hookUpstreamURL(d.Config, d.ManifestFor(req), function, d.Deno != nil)
		},
		Claims:       modelhooks.ClaimsFromBearer(d.Config.JWTSecrets()),
		RequestID:    func(req *http.Request) string { return utilities.GetRequestID(req.Context()) },
		Callback:     d.HookCallback,
		AfterRows:    newAfterRows(d),
		BeforeCalled: noteBeforeHook,
		Admit:        admitBody,
		Refuse:       refuseHookedWrite(d),
		Drafts: modelhooks.NewPostgRESTDrafts(
			func(req *http.Request) string { return PostgRESTUpstream(d.ManifestFor(req), d.Config) },
			d.RestSchema,
			nil,
		),
	}
}

// siteFrameAncestors reads, per request, the origins whose pages may frame the static site besides the
// site itself: Studio's, which shows the site as a live preview (the platform's own on Cloud, the API's
// public origin on self-host, where Studio is mounted), and the ones the project lists.
//
// Nil in dev mode, where any page may frame the site, as any origin may call the API: Studio and the
// app are often on ports of their own there.
func siteFrameAncestors(d *Deps) func() []string {
	if d.Config.Mode == "dev" {
		return nil
	}
	fixed := corsorigins.Union(
		corsorigins.ParseList(d.Config.CorsPlatformOrigins),
		[]string{corsorigins.OriginOf(d.APIExternalURL)},
		corsorigins.ParseList(d.Config.SiteFrameAncestors),
	)
	return func() []string {
		m := d.Baseline
		if d.ManifestFor != nil {
			m = d.ManifestFor(nil)
		}
		if m == nil {
			return fixed
		}
		return append(slices.Clone(fixed), m.FrameAncestors...)
	}
}

// siteCredit reads, per request, whether the site's pages carry the Supatype line. Only the app
// listener asks, which only a managed server has, so a self-hosted site never carries it.
func siteCredit(d *Deps) func() bool {
	return func() bool {
		if d.ManifestFor == nil {
			return false
		}
		m := d.ManifestFor(nil)
		return m != nil && m.SiteCredit != nil && *m.SiteCredit
	}
}

func staticCacheOpts(cfg *config.Config, m *proxy.RouteManifest) static.CacheOpts {
	html := cfg.StaticCacheHTML
	hashed := cfg.StaticCacheHashedAssets
	prefixes := parseStaticPrefixesJSON(cfg.StaticCachePrefixesJSON)
	if m != nil {
		if m.StaticCacheHTML != "" {
			html = m.StaticCacheHTML
		}
		if m.StaticCacheHashedAssets != "" {
			hashed = m.StaticCacheHashedAssets
		}
		if len(m.StaticCachePrefixes) > 0 {
			if prefixes == nil {
				prefixes = make(map[string]string)
			}
			for k, v := range m.StaticCachePrefixes {
				prefixes[k] = v
			}
		}
	}
	return static.CacheOpts{
		HTML:         html,
		HashedAssets: hashed,
		Prefixes:     prefixes,
	}
}

func parseStaticPrefixesJSON(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		logrus.WithError(err).Warn("SUPATYPE_STATIC_CACHE_PREFIXES_JSON: invalid JSON, ignoring")
		return nil
	}
	return out
}

// functionsInvocationProxy forwards to per-tenant / per-function workers or in-process Deno.
