package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/supatype/server/internal/envparse"
	"github.com/supatype/server/internal/jwtsecret"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/utilities"
)

// Defaults that callers need by name as well as by tag.
//
// envconfig applies a `default` tag only through Load, so a zero-value Config
// built directly (a test, an embedder) would otherwise silently lose the
// behaviour the tag describes. Declaring them here lets the consumer fall back
// to the same value, and TestTagDefaultsMatchConstants stops the two drifting.
const (
	// DefaultControlPlaneURL is the self-host control plane behind /platform/v1.
	DefaultControlPlaneURL = "http://control-plane:8080"
	// DefaultCloudActivityURL is the control plane that receives activity
	// touches and answers project-to-org lookups.
	DefaultCloudActivityURL = "http://control-plane:4001"
	// DefaultIntegrationsEventRetention is how long a handled inbound event is kept.
	DefaultIntegrationsEventRetention = 7 * 24 * time.Hour
	// DefaultIntegrationsFailedEventRetention is how long an event that gave up is kept for replay.
	DefaultIntegrationsFailedEventRetention = 30 * 24 * time.Hour
)

// Config holds configuration for the supatype-server outer layer.
// It is loaded from environment variables (SUPATYPE_* prefix) and `.env` files
// loaded by LoadDotEnvForServe (or LoadDotEnv) before this is parsed.
type Config struct {
	// Mode controls TLS and tenant resolution behaviour.
	// "dev" = no TLS, permissive CORS, Vite HMR proxy
	// "standalone" = ACME TLS, configurable CORS
	// "managed" = HMAC tenant header verification, keyspace config cache
	Mode string `envconfig:"SUPATYPE_MODE" default:"dev"`

	// SupatypeURL is the public base URL of this deployment (injected into the Deno edge subprocess as SUPATYPE_URL).
	// When empty, serve falls back to API_EXTERNAL_URL from the auth configuration, for the Deno child
	// and for the public env endpoints.
	SupatypeURL string `envconfig:"SUPATYPE_URL"`

	// AnonKey is the publishable anon JWT (SUPATYPE_ANON_KEY for edge functions).
	AnonKey string `envconfig:"SUPATYPE_ANON_KEY"`

	// PublicEnv serves the deployment's public address and anon key at /supatype-env.json and
	// /supatype-env.js, for `supatype build` and for a static app's script tag. On by default;
	// SUPATYPE_PUBLIC_ENV=false answers both with 404, for an API-only project.
	PublicEnv DefaultOnSwitch `envconfig:"SUPATYPE_PUBLIC_ENV"`

	// CorsAllowOrigins is a comma-separated list of browser Origins added to the default CORS
	// allowlist, after the site URL (managed: then the manifest's cors_allowed_origins). A list
	// saved from Studio replaces the default. Applied outside tenant HMAC so OPTIONS preflight is
	// not blocked. `*` allows every origin, and only when written here or saved.
	CorsAllowOrigins string `envconfig:"SUPATYPE_CORS_ALLOW_ORIGINS"`

	// CorsPlatformOrigins are origins the hosting platform needs whatever the project saves:
	// Cloud's own Studio signs members in to the project's auth from the browser. Comma-separated;
	// self-host leaves it empty.
	CorsPlatformOrigins string `envconfig:"SUPATYPE_CORS_PLATFORM_ORIGINS"`

	// SiteFrameAncestors is a comma-separated list of origins whose pages may show the static site in
	// a frame, besides the site itself, the origin Studio is on and CorsPlatformOrigins, which are
	// always allowed. The CLI fills it from `site.frameAncestors` in supatype.config.ts; managed mode
	// reads the manifest's frame_ancestors instead. `*` lets any page frame the site.
	SiteFrameAncestors string `envconfig:"SUPATYPE_SITE_FRAME_ANCESTORS"`

	// AppMode controls how the root path "/" is handled.
	// "none" = 404
	// "static" = serve files from AppStaticDir
	// "proxy" = reverse proxy to AppUpstream
	AppMode string `envconfig:"SUPATYPE_APP_MODE" default:"none"`

	// AppStaticDir is the directory to serve static files from (AppMode=static).
	AppStaticDir string `envconfig:"SUPATYPE_APP_STATIC_DIR"`

	// StaticCacheHTML overrides Cache-Control for HTML and SPA fallback (manifest may override).
	StaticCacheHTML string `envconfig:"SUPATYPE_STATIC_CACHE_HTML"`

	// StaticCacheHashedAssets overrides Cache-Control for hashed asset URL prefixes (manifest may override).
	StaticCacheHashedAssets string `envconfig:"SUPATYPE_STATIC_CACHE_HASHED_ASSETS"`

	// StaticCachePrefixesJSON is optional JSON object mapping URL path prefix → Cache-Control.
	// Example: {"\/blog\/":"public, max-age=300"}. Manifest static_cache_prefixes merges over these keys.
	StaticCachePrefixesJSON string `envconfig:"SUPATYPE_STATIC_CACHE_PREFIXES_JSON"`

	// AppSPAFallback enables serving index.html for unmatched paths (AppMode=static).
	AppSPAFallback bool `envconfig:"SUPATYPE_APP_SPA_FALLBACK" default:"true"`

	// AppSPAFallbackFromConfig is true when the project's config set the fallback (build.spa) rather
	// than leaving it to its default. The CLI says so; Studio labels the value by it.
	AppSPAFallbackFromConfig bool `envconfig:"SUPATYPE_APP_SPA_FALLBACK_FROM_CONFIG" default:"false"`

	// AppUpstream is the URL to reverse proxy to (AppMode=proxy).
	AppUpstream string `envconfig:"SUPATYPE_APP_UPSTREAM"`

	// ViteDevURL is the Vite dev server base URL for HMR when SUPATYPE_MODE=dev (e.g. http://127.0.0.1:5173).
	// When empty, dev mode falls back to SUPATYPE_APP_UPSTREAM only if app mode is not "proxy".
	ViteDevURL string `envconfig:"SUPATYPE_VITE_DEV_URL"`

	// TLSDomain is the domain to provision a Let's Encrypt certificate for (Mode=standalone).
	TLSDomain string `envconfig:"SUPATYPE_TLS_DOMAIN"`

	// TLSACMECacheDir is the directory to cache ACME certificates in.
	TLSACMECacheDir string `envconfig:"SUPATYPE_TLS_ACME_CACHE_DIR" default:"~/.supatype/acme"`

	// ACMEHTTPAddr is the listen address for the HTTP-01 challenge handler (standalone + TLS domain).
	// Default ":80". Use e.g. ":8080" when binding port 80 is not possible (you must forward port 80 externally).
	ACMEHTTPAddr string `envconfig:"SUPATYPE_ACME_HTTP_ADDR" default:":80"`

	// ManifestPath is the path to the .supatype/manifest.json route manifest file.
	ManifestPath string `envconfig:"SUPATYPE_MANIFEST_PATH" default:".supatype/manifest.json"`

	// AdminConfigPath is the path to the .supatype/admin-config.json file generated by the engine.
	// Served at POST /studio-config for the Studio UI.
	AdminConfigPath string `envconfig:"SUPATYPE_ADMIN_CONFIG_PATH" default:".supatype/admin-config.json"`

	// ApiConfigPath is the path to the .supatype/api-config.json file managed by the admin API.
	ApiConfigPath string `envconfig:"SUPATYPE_API_CONFIG_PATH" default:".supatype/api-config.json"`

	// TenantHMACSecret is the platform-wide HMAC secret the tenant signature used to be made with
	// directly (Mode=managed). It is the transition fallback: accepted for as long as it is set, and
	// removing it turns it off. See the README, "Tenant signing keys".
	TenantHMACSecret string `envconfig:"SUPATYPE_TENANT_HMAC_SECRET"`

	// TenantSigningKey is this gateway's own tenant key, derived as modes.TenantKey(master, tenant).
	// A tenant gateway (ManagedProjectRef set) holds this and nothing else, and accepts only requests
	// signed for its own ref.
	TenantSigningKey string `envconfig:"SUPATYPE_TENANT_SIGNING_KEY"`

	// TenantMasterSecret is the master the platform server (ManagedProjectRef empty) derives each
	// tenant's key from, per request. Never set on a tenant gateway.
	TenantMasterSecret string `envconfig:"SUPATYPE_TENANT_MASTER_SECRET"`

	// KeyspaceAddr is the RESP address of the keyspace holding the tenant config
	// cache (Mode=managed) and the REST response cache. It is pg_keyspace inside
	// Postgres, or a Valkey or Redis server where a deployment points it at one;
	// what the address has to answer is RESP, not a particular product.
	//
	// Read through KeyspaceAddress, which also accepts the three older spellings.
	KeyspaceAddr string `envconfig:"SUPATYPE_KEYSPACE_ADDR"`

	// KeyspaceAddrBare is the unprefixed spelling, for a deployment that sets its
	// variables without the SUPATYPE_ prefix. Same value, lower precedence.
	KeyspaceAddrBare string `envconfig:"KEYSPACE_ADDR"`

	// ProjectKeyspaceAddr is the RESP address of *this project's own* keyspace,
	// which holds its REST response cache and nothing else.
	//
	// It is a second address because the two keyspaces hold different kinds of
	// thing. The tenant configuration and the wrapped DB credentials are platform
	// state: one control plane writes them centrally, and a pod that cannot read
	// them cannot serve. A cached response belongs to the project, is worth
	// nothing to anyone else, and is best kept in the project's own Postgres,
	// where its memory is charged to that project and its statistics describe
	// that project without anything having to be filtered per tenant.
	//
	// Unset, it falls back to KeyspaceAddress, which is the single-keyspace
	// deployment: self-host, dev, and cloud before the split. Read through
	// ProjectKeyspaceAddress.
	ProjectKeyspaceAddr string `envconfig:"SUPATYPE_PROJECT_KEYSPACE_ADDR"`

	// ProjectKeyspaceAddrBare is the unprefixed spelling. Same value, lower
	// precedence.
	ProjectKeyspaceAddrBare string `envconfig:"PROJECT_KEYSPACE_ADDR"`

	// KeyspaceUsername and KeyspacePassword are the credentials sent to the
	// platform keyspace, and to the project keyspace only when both share one
	// address and so one client. pg_keyspace requires a password, so a keyspace
	// reachable from the network is not open to anyone who can reach the port.
	// Read through LoadKeyspaceCredentials, which states the precedence and the
	// default username.
	KeyspaceUsername string `envconfig:"SUPATYPE_KEYSPACE_USERNAME"`
	KeyspacePassword Secret `envconfig:"SUPATYPE_KEYSPACE_PASSWORD"`

	// ProjectKeyspaceUsername and ProjectKeyspacePassword are the credentials
	// sent to a project keyspace at its own address. They never fall back to
	// the platform pair: the project's credentials are handed to its users, and
	// the platform keyspace holds every tenant's configuration.
	// LoadKeyspaceCredentials refuses a project password equal to the platform
	// one.
	ProjectKeyspaceUsername string `envconfig:"SUPATYPE_PROJECT_KEYSPACE_USERNAME"`
	ProjectKeyspacePassword Secret `envconfig:"SUPATYPE_PROJECT_KEYSPACE_PASSWORD"`

	// KeyspacePasswordFile and ProjectKeyspacePasswordFile name files holding
	// each password, for a deployment that mounts secrets as files rather than
	// putting them in the environment. LoadKeyspaceCredentials reads them;
	// setting a password and its file together is refused there.
	KeyspacePasswordFile        string `envconfig:"SUPATYPE_KEYSPACE_PASSWORD_FILE"`
	ProjectKeyspacePasswordFile string `envconfig:"SUPATYPE_PROJECT_KEYSPACE_PASSWORD_FILE"`

	// KeyspaceKeyLayout is how this process names keys in the platform keyspace:
	// empty or "legacy" (`tenant:{ref}:...`, self-host and dev), "scoped" (a login
	// the keyspace scopes to one tenant, which sends keys relative to it), or
	// "prefixed" (an exempt login reading `{ref}:...` beside scoped gateways).
	// Parsed by keyspace.ParseKeyLayout when the keyspace is opened.
	KeyspaceKeyLayout string `envconfig:"SUPATYPE_KEYSPACE_KEY_LAYOUT"`

	// ManagedProjectRef is the cloud project ref (slug) for a single-tenant managed pod.
	// When set with Mode=managed and a keyspace address, the route manifest is merged
	// from keyspace keys tenant:{ref}:config and tenant:{ref}:manifest.
	// When empty (with managed + a keyspace), manifests are resolved per request from
	// X-Supatype-Tenant (after HMAC verification) with a short TTL cache.
	ManagedProjectRef string `envconfig:"SUPATYPE_MANAGED_PROJECT_REF"`

	// StudioRoleURL and StudioRoleToken, both set, turn on the Cloud Studio role fallback
	// (managed mode): a signed-in user with no `_supatype.studio_members` row in this
	// project is looked up at `GET <StudioRoleURL>?user_id=<sub>` with the token as a
	// bearer. With either empty, only the project's own membership rows count, as on
	// self-host. A token without a URL is refused at start.
	StudioRoleURL   string `envconfig:"SUPATYPE_STUDIO_ROLE_URL"`
	StudioRoleToken Secret `envconfig:"SUPATYPE_STUDIO_ROLE_TOKEN"`

	// InternalAddr is the listen address of the internal entrance (Mode=managed, ManagedProjectRef
	// set), such as ":9990": the way a project's own functions and hooks call its API from inside
	// the cluster, without a Kong signature. Empty, there is no internal entrance. The network policy
	// must keep it reachable from the project's own namespace only.
	InternalAddr string `envconfig:"SUPATYPE_INTERNAL_ADDR"`

	// AppAddr is the listen address of the app listener (Mode=managed, ManagedProjectRef set), such as
	// ":9998": it serves the project's static site and the public env, and nothing of the API. Empty,
	// there is no app listener. Kong routes the project's own host to it.
	AppAddr string `envconfig:"SUPATYPE_APP_ADDR"`

	// SiteDir is where the app listener keeps the site it serves (an emptyDir): blobs and versions.
	SiteDir string `envconfig:"SUPATYPE_SITE_DIR"`

	// SiteSourceURL is the control plane's base URL, where the site is downloaded from. Set in the
	// environment, never taken from the keyspace.
	SiteSourceURL string `envconfig:"SUPATYPE_SITE_SOURCE_URL"`

	// SiteMaxBytes is the fallback byte budget for the site, used only when the site pointer in the
	// tenant config carries no max_bytes. Optional: the pointer's value is the plan's cap and follows a
	// plan change without a restart.
	SiteMaxBytes int64 `envconfig:"SUPATYPE_SITE_MAX_BYTES"`

	// DenoPath is the path to the deno binary.
	DenoPath string `envconfig:"SUPATYPE_DENO_PATH" default:"deno"`

	// DenoFunctionsDir is the directory containing edge functions.
	DenoFunctionsDir string `envconfig:"SUPATYPE_DENO_FUNCTIONS_DIR" default:"functions"`

	// DenoServeScript is the router entry .ts passed to `deno run` (generated by CLI `supatype dev`).
	// When set, Deno invokes this script; otherwise the server falls back to DenoFunctionsDir (legacy).
	DenoServeScript string `envconfig:"SUPATYPE_DENO_SERVE_SCRIPT"`

	// DenoDenyRead is passed to the Deno subprocess as --deny-read: paths function code may not read.
	// Native `supatype dev` names the project's env files and credentials.
	DenoDenyRead string `envconfig:"SUPATYPE_DENO_DENY_READ"`

	// DenoPort is the port deno will listen on (proxied by supatype-server).
	DenoPort string `envconfig:"SUPATYPE_DENO_PORT" default:"8001"`

	// FunctionsLogToStdout also writes each edge function worker line to this server's own output,
	// prefixed with the function name. Off by default: the lines are always kept for Studio, and a
	// hosted server's logs are not the place to repeat a customer's function output. Native
	// `supatype dev` turns it on so a function's console.log shows in the dev terminal.
	FunctionsLogToStdout bool `envconfig:"SUPATYPE_FUNCTIONS_LOG_TO_STDOUT"`

	// FunctionsWorkerURL is the base URL of an external functions worker (Deno runtime).
	// When set, supatype-server proxies /functions/v1 here and does not start an in-process Deno subprocess.
	FunctionsWorkerURL string `envconfig:"SUPATYPE_FUNCTIONS_WORKER_URL"`

	// WorkerSecret signs this server's own calls to the functions worker: hooks, the log tail and the
	// function list, which queue handlers are probed with. The worker refuses them unsigned
	// (internal/workerauth). It is never sent. Held by this server and the worker alone; a server that
	// runs Deno itself hands it to that child, which withholds it from functions.
	WorkerSecret string `envconfig:"SUPATYPE_WORKER_SECRET" json:"-"`

	// RealtimeURL is the base URL of the external realtime service (WebSocket + /health).
	// When set, supatype-server proxies /realtime/v1 here instead of using an in-process hub.
	RealtimeURL string `envconfig:"SUPATYPE_REALTIME_URL"`

	// PostgRESTURL is the upstream PostgREST URL.
	PostgRESTURL string `envconfig:"SUPATYPE_POSTGREST_URL" default:"http://localhost:3000"`

	// GraphQLURL is the upstream pg_graphql URL. Unset, GraphQL goes to
	// PostgRESTURL, where pg_graphql is an RPC; a tag default here used to make
	// that fallback unreachable and sent GraphQL to localhost:3000 instead.
	GraphQLURL string `envconfig:"SUPATYPE_GRAPHQL_URL"`

	// GraphQLDisabled answers /graphql/v1 with 501 graphql_unavailable instead of
	// forwarding it, for a stack whose Postgres has no pg_graphql (native
	// `supatype dev`). Off by default, so every Config built without it serves
	// GraphQL as before.
	GraphQLDisabled bool `envconfig:"SUPATYPE_GRAPHQL_DISABLED"`

	// GraphQLDisabledReason says why SUPATYPE_GRAPHQL_DISABLED is set. "project" means the
	// project switched GraphQL off (`services.graphql: false`), which `supatype self-host`
	// renders so a self-hosted stack gives the answer a Cloud project does. Unset, GraphQL is
	// off because the stack has no pg_graphql (native `supatype dev`).
	GraphQLDisabledReason string `envconfig:"SUPATYPE_GRAPHQL_DISABLED_REASON"`

	// StorageDisabled answers every /storage/v1 request with 503
	// storage_unavailable, whatever STORAGE_PROVIDER or the storage URLs say.
	// Native `supatype dev` sets it when its storage service could not start:
	// falling back to the built-in object store would serve objects with no
	// read rules applied. Off by default.
	StorageDisabled bool `envconfig:"SUPATYPE_STORAGE_DISABLED"`

	// StorageURL is the upstream storage service URL (used when StorageProvider != "local").
	StorageURL string `envconfig:"SUPATYPE_STORAGE_URL" default:"http://localhost:5000"`

	// StorageProvider controls which storage backend is used.
	// "":      proxy to StorageURL, the storage service.
	// "local": the built-in filesystem store. Deprecated and unsupported; not
	//          mounted by default. Prefer the storage service.
	StorageProvider string `envconfig:"STORAGE_PROVIDER"`

	// StoragePath is the root directory of the built-in filesystem store, read only
	// when StorageProvider == "local". Deprecated and unsupported; not mounted by
	// default. Prefer the storage service.
	StoragePath string `envconfig:"STORAGE_PATH"`

	// StorageAllowLocal opts in to the built-in filesystem store. Off by
	// default: without it a configured local store is not mounted and /storage/v1
	// answers 503.
	StorageAllowLocal bool `envconfig:"STORAGE_ALLOW_LOCAL"`

	// JWTSecret is the HS256 secret used to validate Bearer tokens issued by the auth service.
	// The same variable the auth service reads for its own JWT configuration:
	// the gateway verifies tokens the auth service issues, so a second secret
	// would mean the gateway rejecting its own service's tokens.
	JWTSecret string `envconfig:"SUPATYPE_JWT_SECRET"`

	// JWTSecretPrevious is the secret JWTSecret replaced, as "<unix expiry>:<secret>" (jwtsecret). Until
	// the expiry a verifier accepts a signature made with it as well as with JWTSecret; nothing is ever
	// signed with it. Unset outside a rotation window.
	JWTSecretPrevious string `envconfig:"SUPATYPE_JWT_SECRET_PREVIOUS"`

	// JWTAud is the user audience the auth service issues tokens with, the same variable it reads.
	// A token that names another audience and not this one (an MCP token) is refused everywhere
	// but the MCP's own routes (tokenaud, audience_guard.go). Empty means "authenticated".
	JWTAud string `envconfig:"SUPATYPE_JWT_AUD"`

	// MCPGatewayKey is this project's MCP gateway key (internal/mcpproof). A call carrying an MCP
	// token is admitted on the MCP's routes only with a proof made under it. Unset, MCP tokens are
	// refused everywhere.
	MCPGatewayKey Secret `envconfig:"SUPATYPE_MCP_GATEWAY_KEY"`

	// TenantKeyVersion is the version of this project's per-tenant keys (Supatype Cloud writes it into the
	// tenant Secret). Unset means 1. A gateway that refuses a call because its MCP proof does not verify
	// says this number in X-Supatype-Key-Version, so the shared MCP can derive the key for it. Read it with
	// KeyVersion; Load refuses a value that is not a whole number of at least 1.
	TenantKeyVersion string `envconfig:"SUPATYPE_TENANT_KEY_VERSION"`

	// ServiceRoleKey is the project's service role key. Callers present it to
	// reach service-role-only routes, and the gateway uses it itself only where a
	// request is explicitly elevated (Studio admins, the model-hook previous()
	// callback). It is never substituted for a caller's own credentials on a
	// data route.
	ServiceRoleKey string `envconfig:"SUPATYPE_SERVICE_ROLE_KEY"`

	// DBCredentialsKEK is the base64-encoded 32-byte key used to encrypt managed DB credentials in the keyspace.
	DBCredentialsKEK string `envconfig:"SUPATYPE_DB_CREDENTIALS_KEK"`

	// AllowSecretReadback controls whether non-managed modes can return DB passwords via admin endpoints.
	AllowSecretReadback bool `envconfig:"SUPATYPE_ALLOW_SECRET_READBACK" default:"false"`

	// OuterLogLevel is the logrus level for supatype-server outer mux JSON access logs only (trace|debug|info|warn|error|fatal|panic).
	// At debug, /health and /health/ready lines are included; at info they are omitted to reduce noise.
	OuterLogLevel string `envconfig:"SUPATYPE_OUTER_LOG_LEVEL" default:"info"`

	// HealthSelfBaseURL overrides the outer base URL used to probe GET /realtime/v1/health from /health/ready
	// (e.g. https://public.example.com when the process cannot infer a correct URL).
	HealthSelfBaseURL string `envconfig:"SUPATYPE_HEALTH_SELF_BASE_URL"`

	// The fields below were read directly with os.Getenv from inside twelve
	// packages that took no configuration at all. They are declared here so the
	// whole surface is in one greppable place and every reader is handed a value
	// instead of reaching for the process environment.
	//
	// The struct is flat on purpose. Nesting would make envconfig derive a
	// prefixed key per field (CLOUD_SUPATYPE_CLOUD_ACTIVITY_URL and the like),
	// which adds names to the environment surface that nothing sets.

	// ── Platform control plane and cloud metering ────────────────────────────

	// CloudActivityEnabled turns on per-request activity reporting and auth MAU
	// metering. Tenant gateway pods set it; nothing else should.
	CloudActivityEnabled StrictBool `envconfig:"SUPATYPE_CLOUD_ACTIVITY_ENABLED"`

	// CloudActivityURL is the control plane that receives activity touches and
	// answers project-to-org lookups.
	CloudActivityURL string `envconfig:"SUPATYPE_CLOUD_ACTIVITY_URL" default:"http://control-plane:4001"`

	// ControlPlaneURL is the self-host control plane behind /platform/v1. It is
	// a different service from CloudActivityURL despite the similar name.
	ControlPlaneURL string `envconfig:"SUPATYPE_CONTROL_PLANE_URL" default:"http://control-plane:8080"`

	// ControlPlaneSecret is presented to the control plane on every request
	// forwarded under /platform/v1. The control plane shares a network with the
	// functions worker, which runs user code, so it answers only callers that
	// hold this; the gateway is the only one given it.
	ControlPlaneSecret string `envconfig:"SUPATYPE_CONTROL_PLANE_SECRET"`

	// InternalHMACSecret signs calls to the cloud control plane (CloudActivityURL).
	// On Cloud it is this tenant's own key, derived by the control plane, which
	// signs only calls about this project. It is unrelated to ControlPlaneSecret above.
	InternalHMACSecret string `envconfig:"SUPATYPE_INTERNAL_HMAC_SECRET"`

	// NonProd marks a staging or preview deployment: robots are told to stay out.
	NonProd StrictBool `envconfig:"SUPATYPE_NONPROD"`

	// BlockBotUA refuses crawler user agents outright. Only consulted in NonProd.
	BlockBotUA StrictBool `envconfig:"SUPATYPE_BLOCK_BOT_UA"`

	// MAUEmailSalt salts the hashed email used to deduplicate monthly active
	// users. Without it the dedupe key falls back to the local user id.
	MAUEmailSalt string `envconfig:"MAU_EMAIL_SALT"`

	// ValkeyAddr and ValkeyAddrLegacy are the spellings from before the store
	// became pg_keyspace. They are accepted, not deprecated out: the values live
	// in .env files and compose overrides this repository does not own, and a
	// self-hoster who upgrades the binary should not lose their cache to a
	// renamed variable. KeyspaceAddress states the precedence.
	ValkeyAddr       string `envconfig:"SUPATYPE_VALKEY_ADDR"`
	ValkeyAddrLegacy string `envconfig:"VALKEY_ADDR"`

	// ── Database access for server-side features ─────────────────────────────

	// SQLDatabaseURL is the DSN for the Studio SQL runner and Studio membership
	// lookups, preferred over DatabaseURL so a deployment can point admin
	// features at a different role than the app's.
	SQLDatabaseURL string `envconfig:"SUPATYPE_SQL_DATABASE_URL"`

	// SQLEditorDatabaseURL is the DSN the Studio SQL editor's POST /sql runs on.
	// It connects as supatype_sql_editor, a non-superuser member of the database
	// owner, so arbitrary SQL from Studio no longer runs as a superuser. Empty
	// means the editor shares SQLDSN, which is how deployments from before the
	// variable existed keep working.
	SQLEditorDatabaseURL string `envconfig:"SUPATYPE_SQL_EDITOR_DATABASE_URL"`

	// ChangeLogDatabaseURL is the DSN the after-hook change-log listener reads its replication
	// slot on. Creating and reading a logical slot needs the REPLICATION attribute, which the
	// role behind SQLDSN may rightly lack (Cloud's project role is NOREPLICATION), so a
	// deployment can give the listener a login of its own. Empty means the listener shares
	// SQLDSN, as self-host does.
	ChangeLogDatabaseURL string `envconfig:"SUPATYPE_CHANGELOG_DATABASE_URL"`

	// DataDatabaseURL is the DSN of the app MCP's transaction path (internal/txwrite): the project
	// database as `supatype_mcp_data`, a login that is a member of `authenticated` and of no other role, so
	// every statement runs as the caller after SET LOCAL ROLE, a missed switch reaches no table and no
	// switch can reach service_role. The pool refuses a login with any other membership, or one that
	// can reach a superuser or BYPASSRLS role (txwrite.CheckLogin). It has no fallback: SQLDSN, the
	// editor and DatabaseURL are owner, admin or BYPASSRLS logins, so with this empty the path is off
	// and its routes answer 503 tx_path_unavailable.
	DataDatabaseURL string `envconfig:"SUPATYPE_DATA_DATABASE_URL"`

	// DataExtraSearchPath is PostgREST's db-extra-search-path as the deployment gave it to PostgREST,
	// comma separated. The transaction path appends it to the profile schema, as PostgREST does.
	DataExtraSearchPath string `envconfig:"SUPATYPE_DATA_EXTRA_SEARCH_PATH"`

	// DataPoolMaxConns bounds the transaction path's own pool. 4 by default; a deployment on a tier
	// with a small connection budget (Cloud Free) sets 2.
	DataPoolMaxConns int `envconfig:"SUPATYPE_DATA_POOL_MAX_CONNS" default:"4"`

	// AppMCPRestCalls is the most app MCP calls on PostgREST at once, counting what their functions ask of the
	// API with the token they are given. Set it below PostgREST's own pool
	// (db-pool, 10 by default), so the project's normal API always has connections the app MCP cannot
	// take. A deployment whose PostgREST has a pool of 1 (Cloud Free) sets 1.
	AppMCPRestCalls LineCount `envconfig:"SUPATYPE_APP_MCP_REST_CALLS" default:"8"`

	// AppMCPFunctionCalls is the most app MCP function tools running at once. The default is what a project
	// could have in flight before there was a line, so an app whose functions are slow is refused no more
	// than it was.
	AppMCPFunctionCalls LineCount `envconfig:"SUPATYPE_APP_MCP_FUNCTION_CALLS" default:"64"`

	// AppMCPCallsPerUser is the most app MCP calls one user runs at once in one lane (data, functions,
	// transactions). It is also the ceiling of a project's own mcp_app.limits.per_user_in_flight.
	AppMCPCallsPerUser LineCount `envconfig:"SUPATYPE_APP_MCP_CALLS_PER_USER" default:"10"`

	// AppMCPWaitingPerUser is how many more calls than that one user may have in a lane, waiting.
	AppMCPWaitingPerUser LineCount `envconfig:"SUPATYPE_APP_MCP_WAITING_PER_USER" default:"20"`

	// AppMCPMaxWaiting is the most app MCP calls waiting in one lane over all users, which bounds the
	// memory they hold.
	AppMCPMaxWaiting LineCount `envconfig:"SUPATYPE_APP_MCP_MAX_WAITING" default:"100"`

	// IntegrationsEventRetention is how long an inbound event that was handled (state done) is kept
	// before the leader's retention pass deletes it. A Go duration; 168h (7 days) by default.
	IntegrationsEventRetention time.Duration `envconfig:"SUPATYPE_INTEGRATIONS_EVENT_RETENTION" default:"168h"`

	// IntegrationsFailedEventRetention is how long an inbound event that gave up (state dead) is kept,
	// so it can still be replayed. A Go duration; 720h (30 days) by default.
	IntegrationsFailedEventRetention time.Duration `envconfig:"SUPATYPE_INTEGRATIONS_FAILED_EVENT_RETENTION" default:"720h"`

	// IntegrationsAllowPrivateAddresses turns off the address guard on outbound calls to an
	// integration's service, for a self-host service on its own network. Off by default: every call
	// to an integration refuses private, loopback and link-local addresses. Cloud never sets it.
	IntegrationsAllowPrivateAddresses bool `envconfig:"SUPATYPE_INTEGRATIONS_ALLOW_PRIVATE_ADDRESSES" default:"false"`

	// SiteRebuildAllowPrivateAddresses turns off the address guard, and the https requirement, on the
	// request a content rebuild sends to its target, for a self-host CI or webhook on its own network.
	// Off by default. Cloud never sets it: the control plane sends there.
	SiteRebuildAllowPrivateAddresses bool `envconfig:"SUPATYPE_SITE_REBUILD_ALLOW_PRIVATE_ADDRESSES" default:"false"`

	// JobRunRetentionDays and WebhookDeliveryRetentionDays are the self-host defaults for stored
	// history. Cloud overrides them through the tenant config's plan limits.
	JobRunRetentionDays          int `envconfig:"SUPATYPE_JOB_RUN_RETENTION_DAYS" default:"30"`
	WebhookDeliveryRetentionDays int `envconfig:"SUPATYPE_WEBHOOK_DELIVERY_RETENTION_DAYS" default:"30"`

	// EmailDeliveryRetentionDays and EmailsPerHour are the self-host defaults for emails sent when a
	// record changes: how long a sent email is kept, and how many may be sent in an hour. Cloud
	// overrides them through the tenant config's plan limits.
	EmailDeliveryRetentionDays int `envconfig:"SUPATYPE_EMAIL_DELIVERY_RETENTION_DAYS" default:"30"`
	EmailsPerHour              int `envconfig:"SUPATYPE_EMAILS_PER_HOUR" default:"100"`

	// WebhookAllowPrivateAddresses turns off the https requirement and address guard on outbound
	// schema-declared webhooks, for a self-host receiver on the project's own network. Off by default.
	WebhookAllowPrivateAddresses bool `envconfig:"SUPATYPE_WEBHOOK_ALLOW_PRIVATE_ADDRESSES" default:"false"`

	// DatabaseURL is the generic DSN fallback. The auth service reads the same
	// variable through its own configuration, which is one of the connection
	// paths this refactor collapses.
	DatabaseURL string `envconfig:"DATABASE_URL"`

	// SQLSchema is the default schema the SQL runner resolves against.
	SQLSchema string `envconfig:"SUPATYPE_DB_SCHEMA"`

	// SQLRunnerInsecure disables the SQL runner's service-role requirement. It
	// is a development affordance and must never be set in a deployment.
	SQLRunnerInsecure SwitchBool `envconfig:"SUPATYPE_SQLRUNNER_INSECURE"`

	// PostgresPassword is the managed database password the admin API may reveal
	// when AllowSecretReadback permits it.
	PostgresPassword string `envconfig:"POSTGRES_PASSWORD"`

	// DBPublicURL is the project database as the operator's own machine reaches it: host, published
	// port, database and login, with no password. Studio's connection strings are built from it.
	// The CLI sets it for every stack it starts; empty means the database is not published to the
	// host, and Studio says so rather than guessing.
	DBPublicURL string `envconfig:"SUPATYPE_DB_PUBLIC_URL"`

	// DBPoolerURL is a connection pooler in front of that database, in the same form, for a
	// deployment that runs one. Self-host ships none, so it is normally empty.
	DBPoolerURL string `envconfig:"SUPATYPE_DB_POOLER_URL"`

	// KafkaBootstrap is the Kafka listener as the operator's own machine reaches it, as host:port.
	// Empty means the deployment opens no Kafka port.
	KafkaBootstrap string `envconfig:"SUPATYPE_KAFKA_BOOTSTRAP"`

	// KafkaCAFile is the path on the operator's machine of the CA certificate that listener's
	// certificate chains to. It is optional.
	KafkaCAFile string `envconfig:"SUPATYPE_KAFKA_CA_FILE"`

	// ── Studio ───────────────────────────────────────────────────────────────

	// StudioAdminRoles overrides the roles treated as Studio admins,
	// comma-separated.
	StudioAdminRoles string `envconfig:"STUDIO_ADMIN_ROLES"`

	// ── Logging ──────────────────────────────────────────────────────────────

	// LogLevel is the logrus level for the auth service's own logger. The outer
	// access log has its own level in OuterLogLevel.
	LogLevel string `envconfig:"LOG_LEVEL"`
}

// Load parses Config from environment variables (SUPATYPE_* prefix).
// Call LoadDotEnvForServe (or LoadDotEnv) before this to populate the environment from .env.
func Load() (*Config, error) {
	var cfg Config
	if err := envparse.Process("", &cfg); err != nil {
		return nil, err
	}
	if err := cfg.validateStudioRole(); err != nil {
		return nil, err
	}
	if err := cfg.validateKeyVersion(); err != nil {
		return nil, err
	}
	if cfg.DataPoolMaxConns < 1 {
		return nil, fmt.Errorf("config: SUPATYPE_DATA_POOL_MAX_CONNS must be at least 1, got %d", cfg.DataPoolMaxConns)
	}
	cfg.checkAppMCPLine()
	return &cfg, nil
}

// KeyspaceAddress is the RESP address this process caches in, or "" for a
// deployment with no keyspace.
//
// Four spellings resolve to one value. The prefixed, current name wins, then
// its unprefixed form, then the two Valkey-era names in the same order. The
// order matters only for an operator mid-migration who has both set: the one
// they edited most recently is the one they meant, and that is the new one.
func (c *Config) KeyspaceAddress() string {
	for _, addr := range []string{c.KeyspaceAddr, c.KeyspaceAddrBare, c.ValkeyAddr, c.ValkeyAddrLegacy} {
		if addr = strings.TrimSpace(addr); addr != "" {
			return addr
		}
	}
	return ""
}

// ProjectKeyspaceAddress is the RESP address this process caches responses in.
//
// It falls back to KeyspaceAddress rather than to "", and that default is the
// whole compatibility story: a deployment with one keyspace sets one address and
// both halves resolve to it, so nothing changes until an operator deliberately
// splits them. Falling back to "" instead would turn every existing deployment's
// response cache off on upgrade, silently, and look like a performance
// regression rather than a configuration change.
func (c *Config) ProjectKeyspaceAddress() string {
	for _, addr := range []string{c.ProjectKeyspaceAddr, c.ProjectKeyspaceAddrBare} {
		if addr = strings.TrimSpace(addr); addr != "" {
			return addr
		}
	}
	return c.KeyspaceAddress()
}

// DefaultKeyspaceUsername is the user sent with a keyspace password when no
// username is configured. It is the user pg_keyspace creates its password for.
const DefaultKeyspaceUsername = "supatype"

// KeyspaceCredentials is what a keyspace client authenticates with. A zero
// value means send no AUTH at all, which is how every deployment from before
// the password behaves.
type KeyspaceCredentials struct {
	Username string
	Password Secret
}

// errSharedKeyspacePassword refuses a project keyspace password equal to the
// platform one, whether each was set directly or by file and whatever the
// addresses. The project's credentials are handed to its users, so sharing the
// password would hand them the platform keyspace. It names the variables and
// neither value.
var errSharedKeyspacePassword = errors.New("config: SUPATYPE_PROJECT_KEYSPACE_PASSWORD must differ from " +
	"SUPATYPE_KEYSPACE_PASSWORD; the project keyspace's credentials are given to its users")

// LoadKeyspaceCredentials resolves the platform and project keyspace
// credentials, reading any password file, and refuses what cannot be right
// before a keyspace is dialled: a password set both directly and by file, a
// file that cannot be read or holds nothing, and a project password equal to
// the platform one. Every error names variables and paths, never a password.
//
// The platform pair is sent to the platform keyspace, and to the project
// keyspace only when both share one address and so one client. The project
// pair is sent to a project keyspace at its own address and is resolved from
// the project variables only: unset, it is no AUTH, as every project keyspace
// was before passwords, and never the platform pair.
func (c *Config) LoadKeyspaceCredentials() (platform, project KeyspaceCredentials, err error) {
	platform, err = keyspaceCredentialSource{
		name: "SUPATYPE_KEYSPACE_PASSWORD", username: c.KeyspaceUsername,
		password: c.KeyspacePassword, passwordFile: c.KeyspacePasswordFile,
	}.resolve()
	if err != nil {
		return KeyspaceCredentials{}, KeyspaceCredentials{}, err
	}
	project, err = keyspaceCredentialSource{
		name: "SUPATYPE_PROJECT_KEYSPACE_PASSWORD", username: c.ProjectKeyspaceUsername,
		password: c.ProjectKeyspacePassword, passwordFile: c.ProjectKeyspacePasswordFile,
	}.resolve()
	if err != nil {
		return KeyspaceCredentials{}, KeyspaceCredentials{}, err
	}
	if project.Password != "" && project.Password == platform.Password {
		return KeyspaceCredentials{}, KeyspaceCredentials{}, errSharedKeyspacePassword
	}
	return platform, project, nil
}

// keyspaceCredentialSource is where one keyspace's credentials are set: a
// username, and a password given directly or by file. name is the password's
// variable, which errors name in place of the value.
type keyspaceCredentialSource struct {
	name         string
	username     string
	password     Secret
	passwordFile string
}

// resolve reads the password file, if one is named, and pairs the password
// with the username. A username without a password is ignored rather than
// sent: AUTH needs both, and a deployment that set only the username has not
// turned authentication on. A password without a username uses
// DefaultKeyspaceUsername. The password is used exactly as set, because spaces
// can be part of one; only a value that is all whitespace counts as unset, as
// a blank line in a .env does everywhere else.
func (s keyspaceCredentialSource) resolve() (KeyspaceCredentials, error) {
	fromFile, err := readPasswordFile(s.name, s.passwordFile, s.password)
	if err != nil {
		return KeyspaceCredentials{}, err
	}
	password := utilities.FirstNonEmpty(string(fromFile), string(s.password))
	if password == "" {
		return KeyspaceCredentials{}, nil
	}
	user := strings.TrimSpace(s.username)
	if user == "" {
		user = DefaultKeyspaceUsername
	}
	return KeyspaceCredentials{Username: user, Password: Secret(password)}, nil
}

// readPasswordFile reads the password in path, the file named by name+"_FILE",
// or returns "" when no file is named. direct is the password set by name
// itself, which may not be set as well: two sources would leave the operator
// guessing which one the server used.
//
// One trailing newline, LF or CRLF, is stripped, since an editor or `echo`
// adds one that is not part of the password. Nothing else is trimmed.
func readPasswordFile(name, path string, direct Secret) (Secret, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	fileVar := name + "_FILE"
	if strings.TrimSpace(string(direct)) != "" {
		return "", fmt.Errorf("config: set %s or %s, not both", name, fileVar)
	}
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("config: %s names %s, which cannot be read: %w", fileVar, path, err)
	}
	password := stripOneNewline(string(data))
	if strings.TrimSpace(password) == "" {
		return "", fmt.Errorf("config: %s names %s, which holds no password", fileVar, path)
	}
	return Secret(password), nil
}

// stripOneNewline removes one trailing CRLF or LF, and nothing else.
func stripOneNewline(s string) string {
	if strings.HasSuffix(s, "\r\n") {
		return strings.TrimSuffix(s, "\r\n")
	}
	return strings.TrimSuffix(s, "\n")
}

// SQLDSN is the connection string for the server-side features that read the
// project database directly: the Studio SQL runner and Studio membership.
//
// The Supatype-specific variable wins so a deployment can point admin features
// at a different role than the app's. This precedence used to live inside
// a pool package that read them itself, which made it a second, independent
// reader of a connection string the auth service already loads.
func (c *Config) SQLDSN() string {
	if dsn := strings.TrimSpace(c.SQLDatabaseURL); dsn != "" {
		return dsn
	}
	return strings.TrimSpace(c.DatabaseURL)
}

// SQLEditorDSN is the connection string for the Studio SQL editor: the editor
// variable when it is set, and SQLDSN otherwise.
func (c *Config) SQLEditorDSN() string {
	return dsnOr(c.SQLEditorDatabaseURL, c.SQLDSN())
}

// ChangeLogDSN is the connection string for the after-hook change-log listener: its own
// variable when it is set, and SQLDSN otherwise.
func (c *Config) ChangeLogDSN() string {
	return dsnOr(c.ChangeLogDatabaseURL, c.SQLDSN())
}

// DataDSN is the connection string of the transaction path, or "" when the path is off. Unlike the
// others it has no fallback (see DataDatabaseURL).
func (c *Config) DataDSN() string { return strings.TrimSpace(c.DataDatabaseURL) }

// DataExtraSearchPathList is DataExtraSearchPath split on commas, trimmed, blanks dropped.
func (c *Config) DataExtraSearchPathList() []string {
	var out []string
	for _, part := range strings.Split(c.DataExtraSearchPath, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// dsnOr is dsn trimmed, or fallback when dsn is blank.
func dsnOr(dsn, fallback string) string {
	if trimmed := strings.TrimSpace(dsn); trimmed != "" {
		return trimmed
	}
	return fallback
}

// validateStudioRole checks the Studio role fallback's settings. A token needs a URL,
// and the URL must be an absolute http(s) address. A URL with no token is allowed and
// leaves the fallback off: Cloud's template always names the URL, and the token comes
// from a secret that a project not yet reconciled does not have.
func (c *Config) validateStudioRole() error {
	rawURL := strings.TrimSpace(c.StudioRoleURL)
	token := strings.TrimSpace(c.StudioRoleToken.Reveal())
	if rawURL == "" && token != "" {
		return fmt.Errorf("SUPATYPE_STUDIO_ROLE_TOKEN needs SUPATYPE_STUDIO_ROLE_URL")
	}
	if rawURL == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("SUPATYPE_STUDIO_ROLE_URL must be an absolute http or https URL")
	}
	return nil
}

// KeyVersion is the tenant key version this gateway holds: 1 when unset.
func (c *Config) KeyVersion() int {
	if n, ok := mcpproof.ParseKeyVersion(strings.TrimSpace(c.TenantKeyVersion)); ok {
		return n
	}
	return 1
}

// validateKeyVersion refuses a SUPATYPE_TENANT_KEY_VERSION that is set and is not a whole number of at
// least 1. Guessing at a bad value would put the gateway on a key nobody derived.
func (c *Config) validateKeyVersion() error {
	raw := strings.TrimSpace(c.TenantKeyVersion)
	if _, ok := mcpproof.ParseKeyVersion(raw); raw != "" && !ok {
		return fmt.Errorf("SUPATYPE_TENANT_KEY_VERSION must be a whole number of at least 1")
	}
	return nil
}

// IsManaged reports whether this server runs as part of Supatype Cloud (Mode=managed).
func (c *Config) IsManaged() bool {
	return c != nil && strings.TrimSpace(c.Mode) == "managed"
}

// VerifiesTenantHeader reports whether this server checks the signature Kong puts beside
// X-Supatype-Tenant before it serves a request: managed mode with any tenant signing material set,
// which is a per-project gateway and the platform server. In every other mode the header is whatever
// the caller sent, and nothing may be namespaced by it.
func (c *Config) VerifiesTenantHeader() bool {
	if !c.IsManaged() {
		return false
	}
	for _, k := range []string{c.TenantMasterSecret, c.TenantSigningKey, c.TenantHMACSecret} {
		if strings.TrimSpace(k) != "" {
			return true
		}
	}
	return false
}

// JWTSecrets is the secret to verify tokens against: JWTSecret, plus JWTSecretPrevious while its
// rotation window is open. Sign with JWTSecrets().Current(), never with the previous secret.
func (c *Config) JWTSecrets() jwtsecret.Set {
	return jwtsecret.New(c.JWTSecret, c.JWTSecretPrevious, nil)
}
