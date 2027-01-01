package gateway

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/publicenv"
	"github.com/supatype/server/internal/serviceswitch"
	"github.com/supatype/server/internal/studioctx"
)

// The gateway's routes, as data.
//
// This was 328 lines of imperative mounting in which a route's existence, its
// prefix handling, the condition it depended on and the order it had to come in
// were all expressed by where its code sat. Order still matters here, and it is
// still the order of this list, but everything else about a route is now a field
// you can read rather than control flow you have to follow.

// Verb is how a route attaches to the router.
type Verb uint8

const (
	// MountAll attaches a sub-tree, matching the pattern and everything under it.
	MountAll Verb = iota
	// HandleExact attaches one pattern for every method.
	HandleExact
	// GET and POST attach a single method.
	GET
	// POST attaches a single method.
	POST
)

// Route is one entry in the gateway's table.
type Route struct {
	// Pattern is the path it answers on.
	Pattern string
	// Verb is how it attaches.
	Verb Verb
	// Strip removes Pattern from the request path before the handler sees it.
	Strip bool
	// When decides whether the route exists at all. Nil means always.
	When func(*Deps) bool
	// Build returns the handler. Returning nil skips the route, for the cases
	// where the decision cannot be made until the handler is constructed.
	Build func(*Deps) http.Handler
	// Log is written at info when the route is mounted, to keep the startup
	// output the operators read unchanged.
	Log string
	// DataPlane marks a public data-plane route. A request reaching it with a
	// reserved `supatype_` claim, other than through the Studio proxy, is
	// refused (studioctx.RefuseForgedClaim).
	DataPlane bool
}

// Routes is the table, in mount order.
//
// Order is load-bearing in one place: the Studio routes must register before the
// application catch-all at "/", or the catch-all shadows them.
func Routes() []Route {
	return []Route{
		{
			Pattern: "/internal/v0hooks/send-email",
			Verb:    POST,
			When:    func(d *Deps) bool { return d.SendEmail != nil },
			Build:   func(d *Deps) http.Handler { return d.SendEmail },
			Log:     "mux: send-email hook receiver mounted at POST /internal/v0hooks/send-email",
		},
		{
			Pattern: "/admin/v1",
			Verb:    MountAll,
			Strip:   true,
			Build:   buildAdminAPI,
			Log:     "mux: admin API mounted at /admin/v1",
		},
		{
			Pattern: "/studio-config",
			Verb:    POST,
			Build:   buildStudioConfig,
		},
		// Studio membership assignment. Mounted outside /admin/v1, the
		// service-role admin API, because this is authenticated as a project user
		// with a Studio role rather than with the service role key.
		{Pattern: "/admin/studio-roles", Verb: HandleExact, Build: buildStudioMembers},
		{
			Pattern: "/admin/studio-members",
			Verb:    HandleExact,
			Build:   buildStudioMembers,
			Log:     "mux: Studio membership API mounted at /admin/studio-members",
		},
		{Pattern: "/admin/studio-members/*", Verb: HandleExact, Build: buildStudioMembers},
		// Signed preview links. Mounted beside Studio membership rather than under
		// /admin/v1 for the same reason: this is authenticated as a project user
		// with a Studio role, not with the service-role key.
		{
			Pattern: "/admin/preview-links",
			Verb:    HandleExact,
			Build:   buildPreviewLinks,
			Log:     "mux: preview link API mounted at /admin/preview-links",
		},
		// Revoking one link and listing them both live under the collection, so the subtree is
		// mounted rather than each verb being named here.
		{Pattern: "/admin/preview-links/*", Verb: HandleExact, Build: buildPreviewLinks},
		// Which browser origins may call the API. Beside the other Studio APIs, authenticated as a
		// project user with a Studio role, or as the project by the Cloud control plane.
		{
			Pattern: "/admin/cors-origins",
			Verb:    HandleExact,
			Build:   buildCORSOrigins,
			Log:     "mux: CORS origins API mounted at /admin/cors-origins",
		},
		// Exchanging a link for a short-lived token. Deliberately NOT under /admin: the whole point
		// of a preview link is that its holder has no account, so this is the one preview route that
		// cannot require one. The code is the credential.
		{
			Pattern: "/preview-links/resolve",
			Verb:    POST,
			Build:   buildPreviewResolve,
			Log:     "mux: preview link exchange mounted at /preview-links/resolve",
		},
		{
			Pattern: "/sql",
			Verb:    POST,
			Build:   buildSQLRunner,
		},
		// Studio's named, read-only schema queries, for every role with schema view.
		{
			Pattern: "/metadata",
			Verb:    POST,
			Build:   buildMetadata,
		},
		// Its introspect query alone, for every role that may read rows: Data Explorer and the
		// schema screens list a schema's tables and columns through it.
		{
			Pattern: "/metadata/introspect",
			Verb:    POST,
			Build:   buildIntrospect,
		},
		// Allow-listed admin operations that need a superuser connection (SQ2), for the roles
		// that hold the SQL editor: enabling an extension the image ships, and RLS or policy
		// changes on the auth and storage tables through the image's SECURITY DEFINER helpers.
		{
			Pattern: "/studio-admin/extensions",
			Verb:    POST,
			Build:   buildStudioExtensions,
		},
		{
			Pattern: "/studio-admin/rls",
			Verb:    POST,
			Build:   buildStudioRLS,
		},
		{
			Pattern: "/studio-admin/policies",
			Verb:    POST,
			Build:   buildStudioPolicies,
		},
		// The default consent page's own configuration, answered here because the manifest is. Exact, so it
		// wins over the auth service mounted below.
		{Pattern: consentConfigPath, Verb: GET, Build: buildConsentConfig},
		{
			Pattern: "/auth/v1",
			Verb:    MountAll,
			Strip:   true,
			Build:   func(d *Deps) http.Handler { return d.Auth },
		},
		authDiscoveryRoute("oauth-authorization-server"),
		authDiscoveryRoute("openid-configuration"),
		{
			// previous() reads the rows a write is about to change. A failure to
			// build it is not fatal: hooks still run, and the context simply has
			// no previous.
			Pattern: strings.TrimSuffix(modelhooks.PreviousPathPrefix, "/"),
			Verb:    MountAll,
			When:    func(d *Deps) bool { return d.HookCallback != nil },
			Build:   func(d *Deps) http.Handler { return d.HookCallback.Handler() },
			Log:     "mux: hook callback mounted at " + modelhooks.PreviousPathPrefix,
		},
		{
			Pattern:   "/rest/v1",
			Verb:      MountAll,
			Strip:     true,
			Build:     buildREST,
			DataPlane: true,
			Log:       "mux: PostgREST proxy mounted at /rest/v1",
		},
		{
			Pattern:   "/graphql/v1",
			Verb:      MountAll,
			Build:     buildGraphQL,
			DataPlane: true,
			Log:       "mux: GraphQL proxy mounted at /graphql/v1",
		},
		// A parent and its children written in one transaction, for a signed-in caller. The handler checks the
		// user's token itself: the data pool, unlike PostgREST, is not given the project's key to choose a role by.
		{
			Pattern:   "/nested/v1/{table}",
			Verb:      POST,
			Build:     buildNested,
			DataPlane: true,
		},
		{
			Pattern:   "/storage/v1",
			Verb:      MountAll,
			Strip:     true,
			Build:     buildStorage,
			DataPlane: true,
		},
		{
			// More specific than /admin/v1, so the router sends it here rather than to the admin API.
			Pattern: "/admin/v1/functions",
			Verb:    MountAll,
			Build:   buildFunctionsAdmin,
		},
		{
			// The admin API's old address, for a transition: see legacyFunctionsAdmin.
			Pattern: "/functions/v1/admin",
			Verb:    MountAll,
			Build:   buildLegacyFunctionsAdmin,
		},
		schedulesAdminRoute(),
		webhooksAdminRoute(),
		emailsAdminRoute(),
		siteRebuildsRoute(),
		functionsInvocationRoute(),
		// Integrations: signed inbound events, held connection keys and erasure. None is DataPlane: an
		// outside service calls /events/v1 with no API key and proves itself by its signature, and the
		// other two take the service role key. The prefix is kept (no Strip), the service routes on it.
		integrationsRoute("/events/v1"),
		integrationsRoute("/integrations/v1"),
		integrationsRoute("/erasure/v1"),
		{
			Pattern: "/platform/v1",
			Verb:    MountAll,
			Strip:   true,
			Build:   buildPlatform,
			Log:     "mux: Platform control plane proxy mounted at /platform/v1",
		},
		{
			Pattern: "/realtime/v1",
			Verb:    MountAll,
			Strip:   true,
			When: func(d *Deps) bool {
				return serviceswitch.On(d.Baseline, d.Config, proxy.ServiceRealtime) || strings.TrimSpace(d.Config.RealtimeURL) != ""
			},
			Build:     buildRealtime,
			DataPlane: true,
			Log:       "mux: Realtime invocation proxy mounted at /realtime/v1",
		},
		{
			Pattern: "/_vite/*",
			Verb:    HandleExact,
			Strip:   true,
			When:    func(d *Deps) bool { return strings.EqualFold(strings.TrimSpace(d.Config.Mode), "dev") },
			Build:   buildVite,
		},
		// Studio must register before the catch-all below, or "/" shadows it.
		{Pattern: "/studio/auth/verify", Verb: GET, Build: buildStudioVerify},
		// Studio's bootstrap: the schema filtered to what the caller may reach,
		// and what they may do with it. Both answered from the database per
		// request.
		{Pattern: "/studio/schema", Verb: GET, Build: buildStudioSchema},
		{Pattern: "/studio/session", Verb: GET, Build: buildStudioSession},
		// The model summaries from the route manifest, read by the project MCP service.
		{Pattern: "/studio/models", Verb: GET, Build: buildStudioModels},
		// The app MCP's own routes, read from the manifest's mcp_app. The audience guard admits an
		// app-resource token on them only with the MCP's proof; the key exchange takes no bearer, so it
		// checks the proof itself. Exact patterns, so they win over the catch-all below.
		{Pattern: "/app-mcp/auth/verify", Verb: GET, Build: buildAppMCPVerify},
		{Pattern: "/app-mcp/models", Verb: GET, Build: buildAppMCPModels},
		{Pattern: "/app-mcp/auth/key", Verb: POST, Build: buildAppMCPKey},
		{Pattern: "/app-mcp/bulk/{table}", Verb: POST, Build: buildAppMCPBulk},
		{Pattern: "/app-mcp/nested/{table}", Verb: POST, Build: buildAppMCPNested},
		{Pattern: "/app-mcp/origins", Verb: GET, Build: buildAppMCPOrigins},
		// A custom tool, by name: judged and run by the gateway (appmcp_tools.go).
		{Pattern: "/app-mcp/tools/{name}", Verb: POST, Build: buildAppMCPTool},
		{
			Pattern: "/studio/proxy",
			Verb:    MountAll,
			Strip:   true,
			Build:   buildStudioProxy,
			Log:     "mux: Studio auth mounted at /studio/auth/verify and /studio/proxy",
		},
		// The public frontend values, whatever the app mode. Exact patterns, so they win over the
		// catch-all below: over a file of the same name in a static app's dist, the SPA fallback and
		// an app proxy alike.
		{Pattern: publicenv.JSONPath, Verb: HandleExact, Build: buildPublicEnv},
		{
			Pattern: publicenv.ScriptPath,
			Verb:    HandleExact,
			Build:   buildPublicEnv,
			Log:     "mux: public env mounted at " + publicenv.JSONPath + " and " + publicenv.ScriptPath,
		},
		{
			Pattern: "/",
			Verb:    MountAll,
			Build:   buildApp,
		},
	}
}

// integrationsRoute is one prefix of the integrations service, mounted only where the bootstrap
// built it.
func integrationsRoute(prefix string) Route {
	return Route{
		Pattern: prefix,
		Verb:    MountAll,
		When:    func(d *Deps) bool { return d.Integrations != nil },
		Build:   func(d *Deps) http.Handler { return d.Integrations.Handler() },
		Log:     "mux: integrations mounted at " + prefix,
	}
}

// functionsInvocationRoute is /functions/v1, the invocation proxy. A function of its own, since the
// admin API's old address hands it every request that is not administration (legacyFunctionsAdmin).
func functionsInvocationRoute() Route {
	return Route{
		Pattern: "/functions/v1",
		Verb:    MountAll,
		Strip:   true,
		When: func(d *Deps) bool {
			return d.Config.DenoFunctionsDir != "" || strings.TrimSpace(d.Config.FunctionsWorkerURL) != ""
		},
		Build:     buildFunctions,
		DataPlane: true,
		Log:       "mux: Functions invocation proxy mounted at /functions/v1",
	}
}

// authDiscoveryRoute answers the sign-in server's metadata at the address RFC 8414
// section 3.1 gives it: the well-known segment first, then the issuer's /auth/v1 path.
// MCP clients look there first, and without this route the request falls through to the
// app, whose answer decides whether the client carries on. The sign-in server sees the
// path it already serves under /auth/v1.
func authDiscoveryRoute(doc string) Route {
	inner := "/.well-known/" + doc
	return Route{
		Pattern: inner + "/auth/v1",
		Verb:    GET,
		Build: func(d *Deps) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rewritten := r.Clone(r.Context())
				rewritten.URL.Path = inner
				rewritten.URL.RawPath = ""
				d.Auth.ServeHTTP(w, rewritten)
			})
		},
	}
}

// wrappedHandler is a route's handler with its forged-claim refusal and prefix stripping applied,
// or nil when the route builds none.
func wrappedHandler(route Route, d *Deps) http.Handler {
	handler := route.Build(d)
	if handler == nil {
		return nil
	}
	if route.DataPlane {
		handler = studioctx.RefuseForgedClaim(handler)
	}
	if route.Strip {
		handler = http.StripPrefix(strings.TrimSuffix(route.Pattern, "/*"), handler)
	}
	return handler
}

// attach adds one route to the router, honouring its verb and prefix handling.
func attach(r chi.Router, route Route, d *Deps) {
	if route.When != nil && !route.When(d) {
		return
	}
	handler := wrappedHandler(route, d)
	if handler == nil {
		return
	}
	switch route.Verb {
	case MountAll:
		r.Mount(route.Pattern, handler)
	case HandleExact:
		r.Handle(route.Pattern, handler)
	case GET:
		r.Get(route.Pattern, handler.ServeHTTP)
	case POST:
		r.Post(route.Pattern, handler.ServeHTTP)
	}
	if route.Log != "" {
		logrus.Info(route.Log)
	}
}
