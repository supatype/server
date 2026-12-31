package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data"
	"github.com/supatype/server/internal/data/keyspace"
	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/proxy"
)

// The parts of the gateway that decide what a request is told when an upstream
// cannot be worked out, what headers a proxied request carries, and what the
// access log records.

// depsFor builds a Deps over this configuration and manifest.
func depsFor(t *testing.T, cfg *config.Config, manifest *proxy.RouteManifest) *Deps {
	t.Helper()
	if manifest == nil {
		manifest = &proxy.RouteManifest{Schema: "public"}
	}
	resources, err := data.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resources.Close() })

	return NewDeps(
		cfg,
		func(*http.Request) *proxy.RouteManifest { return manifest },
		nil,
		http.NotFoundHandler(),
		nil,
		"test",
		resources,
		http.NotFoundHandler(),
	)
}

// ─── The per-mode middleware stack ────────────────────────────────────────────

// Standalone always puts the CORS layer in front of the mux, with or without an allowlist: with
// none it still refuses every origin but the site URL, where it used to stand aside (SHb).
func TestTheStandaloneChain(t *testing.T) {
	withOrigins := ModeChain(&config.Config{Mode: "standalone", CorsAllowOrigins: "https://app.example"}, nil)
	if len(withOrigins) != 1 {
		t.Fatalf("with an allowlist: %d middleware, want one", len(withOrigins))
	}

	req := httptest.NewRequest(http.MethodGet, "/rest/v1/posts", nil)
	req.Header.Set("Origin", "https://app.example")
	rec := httptest.NewRecorder()
	withOrigins.Then(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Errorf("allow-origin = %q, want the configured origin reflected", got)
	}

	if got := ModeChain(&config.Config{Mode: "standalone"}, nil); len(got) != 1 {
		t.Errorf("with no allowlist: %d middleware, want the CORS layer", len(got))
	}
}

// Managed mode without a JWT secret still builds its chain. Refusing to start
// would take out a pod for a misconfiguration the data plane already handles by
// refusing requests, and the chain is the same shape either way.
func TestTheManagedChainWithoutASecret(t *testing.T) {
	withSecret := ModeChain(&config.Config{Mode: "managed", JWTSecret: "s"}, nil)
	without := ModeChain(&config.Config{Mode: "managed"}, nil)

	if len(withSecret) != len(without) {
		t.Errorf("chains differ in length: %d and %d", len(withSecret), len(without))
	}
}

// ─── What the mounts derive per request ───────────────────────────────────────

// The schema a REST request resolves to: the admin API's override if one is
// set, otherwise the tenant manifest's, otherwise public.
func TestRestSchema(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{Mode: "standalone", ApiConfigPath: filepath.Join(dir, "api.json")}

	fromManifest := depsFor(t, cfg, &proxy.RouteManifest{Schema: "tenant"})
	req := httptest.NewRequest(http.MethodGet, "/posts", nil)
	if got := fromManifest.RestSchema(req); got != "tenant" {
		t.Errorf("schema = %q, want the manifest's", got)
	}

	// A manifest that names none falls back to public.
	blank := depsFor(t, cfg, &proxy.RouteManifest{})
	if got := blank.RestSchema(req); got != "public" {
		t.Errorf("schema = %q, want public", got)
	}

	// And the admin API's override wins over both.
	api := apiconfig.DefaultApiConfig()
	api.Rest.Schema = "override"
	if err := fromManifest.APIStore.Set(t.Context(), api); err != nil {
		t.Fatal(err)
	}
	if got := fromManifest.RestSchema(req); got != "override" {
		t.Errorf("schema = %q, want the admin override", got)
	}
}

// The row cap is sent only when it differs from the default, so an unchanged
// configuration adds no header at all.
func TestRestMaxRows(t *testing.T) {
	dir := t.TempDir()
	d := depsFor(t, &config.Config{Mode: "standalone", ApiConfigPath: filepath.Join(dir, "api.json")}, nil)
	req := httptest.NewRequest(http.MethodGet, "/posts", nil)

	if got := d.RestMaxRows(req); got != "" {
		t.Errorf("with nothing configured: %q, want none", got)
	}

	api := apiconfig.DefaultApiConfig()
	api.Rest.MaxRows = 25
	if err := d.APIStore.Set(t.Context(), api); err != nil {
		t.Fatal(err)
	}
	if got := d.RestMaxRows(req); got != "25" {
		t.Errorf("with a cap: %q, want 25", got)
	}

	// The default is not worth a header.
	api.Rest.MaxRows = apiconfig.DefaultApiConfig().Rest.MaxRows
	if err := d.APIStore.Set(t.Context(), api); err != nil {
		t.Fatal(err)
	}
	if got := d.RestMaxRows(req); got != "" {
		t.Errorf("with the default: %q, want none", got)
	}
}

// A configuration that cannot be read adds no header rather than guessing one.
func TestRestValuesWithAnUnreadableConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	d := depsFor(t, &config.Config{Mode: "standalone", ApiConfigPath: path}, &proxy.RouteManifest{Schema: "tenant"})
	req := httptest.NewRequest(http.MethodGet, "/posts", nil)

	if got := d.RestMaxRows(req); got != "" {
		t.Errorf("max rows = %q, want none", got)
	}
	if got := d.RestSchema(req); got != "tenant" {
		t.Errorf("schema = %q, want the manifest's", got)
	}
}

// A deployment with no database has no admin pool, and the SQL runner is told
// so rather than handed a nil it would dereference.
func TestAdminPoolWithoutADatabase(t *testing.T) {
	d := depsFor(t, &config.Config{Mode: "standalone"}, nil)

	pool, err := d.AdminPool()
	if err == nil {
		t.Error("want an error")
	}
	if pool != nil {
		t.Errorf("pool = %#v, want a nil interface", pool)
	}
}

// The editor pool is told "no database" the same way, as a nil interface.
func TestEditorPoolWithoutADatabase(t *testing.T) {
	d := depsFor(t, &config.Config{Mode: "standalone"}, nil)

	pool, err := d.EditorPool()
	if err == nil {
		t.Error("want an error")
	}
	if pool != nil {
		t.Errorf("pool = %#v, want a nil interface", pool)
	}
}

// POST /sql runs on the editor pool, and the read-only metadata route stays on
// the admin pool. With only an editor DSN configured the two answer differently:
// /sql reaches for a pool and fails to begin, /metadata has no pool at all.
func TestTheSQLRunnerUsesTheEditorPoolAndMetadataTheAdminPool(t *testing.T) {
	d := depsFor(t, &config.Config{
		Mode:                 "standalone",
		ServiceRoleKey:       "k",
		SQLEditorDatabaseURL: "postgres://supatype_sql_editor:x@127.0.0.1:1/none",
	}, nil)

	sqlBody := serveSQLRoute(t, buildSQLRunner(d), "/sql", `{"query":"select 1"}`)
	if !strings.Contains(sqlBody, "failed to begin transaction") {
		t.Errorf("/sql did not run on the editor pool: %s", sqlBody)
	}
	metaBody := serveSQLRoute(t, buildMetadata(d), "/metadata", `{"name":"roles","params":{}}`)
	if !strings.Contains(metaBody, "database not available") {
		t.Errorf("/metadata did not stay on the admin pool: %s", metaBody)
	}
}

// serveSQLRoute posts body to h with the service-role key and returns what it
// answered.
func serveSQLRoute(t *testing.T, h http.Handler, path, body string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("%s: status = %d, want 503 (%s)", path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// A deployment with no database cannot read pg_keyspace's views either, and the
// admin API is handed a nil interface rather than a typed nil it would call a
// method on. The stats routes render that as "unavailable", which is a state,
// not an error: an instance without the extension is a supported instance.
func TestKeyspaceMonitorWithoutADatabase(t *testing.T) {
	d := depsFor(t, &config.Config{Mode: "standalone"}, nil)

	if monitor := d.KeyspaceMonitor(); monitor != nil {
		t.Errorf("monitor = %#v, want a nil interface", monitor)
	}
}

// ─── The GraphQL rewrite ──────────────────────────────────────────────────────

// The GraphQL mount rewrites to the RPC endpoint on a copy, so the caller's own
// request is untouched, and the caller's credentials ride along unchanged.
func TestRewriteToGraphQLRPC(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/graphql/v1?op=x", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer caller")
	req.Header.Set("apikey", "anon-key")

	rpc := rewriteToGraphQLRPC(req)
	if rpc.URL.Path != "/rpc/graphql" {
		t.Errorf("path = %q", rpc.URL.Path)
	}
	if rpc.URL.RawQuery != "" {
		t.Errorf("a POST query string should not reach the RPC call: %q", rpc.URL.RawQuery)
	}
	if req.URL.RawQuery != "op=x" {
		t.Errorf("the original query was changed: %q", req.URL.RawQuery)
	}
	if rpc.Header.Get("Content-Profile") != "graphql_public" {
		t.Errorf("content-profile = %q", rpc.Header.Get("Content-Profile"))
	}
	if req.URL.Path != "/graphql/v1" {
		t.Errorf("the original request was rewritten: %q", req.URL.Path)
	}
	if rpc.Header.Get("Authorization") != "Bearer caller" || rpc.Header.Get("apikey") != "anon-key" {
		t.Errorf("the caller's credentials changed: %q, %q",
			rpc.Header.Get("Authorization"), rpc.Header.Get("apikey"))
	}
}

// ─── The admin config endpoint ────────────────────────────────────────────────

// Studio reads the pushed admin config from here. A project that has not pushed
// is a 404, since there is nothing to render, and anything else is a failure to
// read, which is a different problem.
func TestTheStudioConfigEndpoint(t *testing.T) {
	dir := t.TempDir()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })

	// Signed in as a Studio admin, so the admission this endpoint sits behind is
	// not what is under test here.
	signedIn := &config.Config{Mode: "dev", AdminConfigPath: "admin-config.json", JWTSecret: testJWTSecret}
	notPushed := depsFor(t, signedIn, nil)
	rec := httptest.NewRecorder()
	buildStudioConfig(notPushed).ServeHTTP(rec, studioAdminRequest(t, "/studio/config"))
	if rec.Code != http.StatusNotFound {
		t.Errorf("nothing pushed: status = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}

	// Pushed.
	if err := os.WriteFile("admin-config.json", []byte(`{"adminRoles":["owner"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	buildStudioConfig(notPushed).ServeHTTP(rec, studioAdminRequest(t, "/studio/config"))
	if rec.Code != http.StatusOK {
		t.Fatalf("pushed: status = %d (%s)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("content-type = %q", got)
	}
	if !strings.Contains(rec.Body.String(), "owner") {
		t.Errorf("body = %s", rec.Body.String())
	}

	// A path that cannot be read at all is not a project that has not pushed.
	unreadable := depsFor(t, &config.Config{Mode: "dev", AdminConfigPath: "..", JWTSecret: testJWTSecret}, nil)
	rec = httptest.NewRecorder()
	buildStudioConfig(unreadable).ServeHTTP(rec, studioAdminRequest(t, "/studio/config"))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("unreadable: status = %d, want 500 (%s)", rec.Code, rec.Body.String())
	}
}

// Studio's General settings show the auth service's SITE_URL, which the bootstrap hands the
// gateway with WithSiteURL. The endpoint must carry it alongside the pushed config.
func TestTheStudioConfigEndpointCarriesTheSiteURL(t *testing.T) {
	t.Chdir(t.TempDir()) // the admin config path must be relative to the working directory
	// Built before the push, as TestTheStudioConfigEndpoint is: the deps read admin roles from the
	// file when they are made, and the pushed roles would refuse the signed-in test admin.
	deps := depsFor(t, &config.Config{Mode: "dev", AdminConfigPath: "admin-config.json", JWTSecret: testJWTSecret}, nil)
	WithSiteURL("https://shop.example.com")(deps)
	if err := os.WriteFile("admin-config.json", []byte(`{"adminRoles":["owner"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	buildStudioConfig(deps).ServeHTTP(rec, studioAdminRequest(t, "/studio/config"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var body struct {
		SiteURL    string   `json:"siteUrl"`
		AdminRoles []string `json:"adminRoles"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %q", rec.Body.String())
	}
	if body.SiteURL != "https://shop.example.com" || len(body.AdminRoles) != 1 {
		t.Errorf("body = %s, want the pushed config with siteUrl", rec.Body.String())
	}
}

// studioAdminRequest is a GET from a signed-in Studio admin. With no database the
// gateway falls back to the token's claims, so an admin role claim admits it.
func studioAdminRequest(t *testing.T, path string) *http.Request {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "studio-admin", "role": "admin", "exp": time.Now().Add(time.Hour).Unix(),
	})
	signed, err := token.SignedString([]byte(testJWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+signed)
	return req
}

// ─── Upstreams that cannot be worked out ──────────────────────────────────────

// An upstream URL that will not parse is a bad gateway. Proxying to it would be
// worse: the request would go somewhere nobody chose.
func TestAnUpstreamThatWillNotParse(t *testing.T) {
	cfg := &config.Config{
		Mode:         "standalone",
		PostgRESTURL: "://not a url",
		GraphQLURL:   "://not a url",
	}
	d := depsFor(t, cfg, &proxy.RouteManifest{Schema: "public"})

	for name, handler := range map[string]http.Handler{
		"rest":    restProxyHandler(d),
		"graphql": buildGraphQL(d),
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/posts", nil))
		if rec.Code != http.StatusBadGateway {
			t.Errorf("%s: status = %d, want 502", name, rec.Code)
		}
	}
}

func TestItoa(t *testing.T) {
	if got := itoa(25); got != "25" {
		t.Errorf("itoa(25) = %q", got)
	}
}

// ─── The access log ───────────────────────────────────────────────────────────

// The tenant a request is logged against: the routed header first, then the
// deployment's own project ref in managed mode, and nothing at all otherwise.
func TestTenantForAccessLog(t *testing.T) {
	withContext := func(mode, ref, header string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/rest/v1/posts", nil)
		if header != "" {
			req.Header.Set("X-Supatype-Tenant", header)
		}
		var captured *http.Request
		WithOuterAccessLogContext(mode, ref)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			captured = r
		})).ServeHTTP(httptest.NewRecorder(), req)
		return captured
	}

	for name, tc := range map[string]struct {
		mode, ref, header string
		want              string
	}{
		"the routed tenant":            {"managed", "proj-1", "routed", "routed"},
		"the deployment's own project": {"managed", "proj-1", "", "proj-1"},
		"managed with no project":      {"managed", "", "", ""},
		"a header outside managed":     {"standalone", "", "routed", "routed"},
		"standalone with nothing":      {"standalone", "", "", ""},
		"a header of spaces":           {"managed", "proj-1", "   ", "proj-1"},
	} {
		if got := tenantForAccessLog(withContext(tc.mode, tc.ref, tc.header)); got != tc.want {
			t.Errorf("%s: tenant = %q, want %q", name, got, tc.want)
		}
	}

	// Nothing to read from is nothing, rather than a dereference.
	if got := tenantForAccessLog(nil); got != "" {
		t.Errorf("no request: %q", got)
	}
	if got := outerLogMode(nil); got != "" {
		t.Errorf("outerLogMode(nil) = %q", got)
	}
	if got := outerLogManagedProjectRef(nil); got != "" {
		t.Errorf("outerLogManagedProjectRef(nil) = %q", got)
	}
}

// A level nobody configured, or one nobody recognises, is info: a log that
// stopped recording because of a typo is worse than a noisy one.
func TestTheAccessLogLevel(t *testing.T) {
	for name, tc := range map[string]struct {
		level string
		want  logrus.Level
	}{
		"nothing":         {"", logrus.InfoLevel},
		"only whitespace": {"   ", logrus.InfoLevel},
		"nonsense":        {"chatty", logrus.InfoLevel},
		"warn":            {"warn", logrus.WarnLevel},
		"debug":           {"debug", logrus.DebugLevel},
	} {
		if got := newOuterAccessLogger(&bytes.Buffer{}, tc.level).GetLevel(); got != tc.want {
			t.Errorf("%s: level = %v, want %v", name, got, tc.want)
		}
	}
}

// One JSON line per request, carrying what an operator needs to find it again.
func TestTheAccessLogLine(t *testing.T) {
	var out bytes.Buffer
	logger := newOuterAccessLogger(&out, "debug")

	outerAccessMu.Lock()
	previous := outerAccessLogger
	outerAccessLogger = logger
	outerAccessMu.Unlock()
	t.Cleanup(func() {
		outerAccessMu.Lock()
		outerAccessLogger = previous
		outerAccessMu.Unlock()
	})

	req := httptest.NewRequest(http.MethodPost, "/rest/v1/posts?select=id", nil)
	req.Header.Set("X-Supatype-Tenant", "tenant-1")
	entry := outerAccessLogFormatter{}.NewLogEntry(req)
	entry.Write(http.StatusCreated, 42, nil, 3*time.Millisecond, nil)

	var line map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &line); err != nil {
		t.Fatalf("not one JSON line: %q", out.String())
	}
	for _, field := range []string{"component", "method", "path", "status", "duration_ms", "tenant"} {
		if _, present := line[field]; !present {
			t.Errorf("%s is missing from %v", field, line)
		}
	}
	if line["method"] != http.MethodPost || line["path"] != "/rest/v1/posts" {
		t.Errorf("line = %v", line)
	}
	if line["tenant"] != "tenant-1" {
		t.Errorf("tenant = %v", line["tenant"])
	}
}

// Health checks are logged at debug, so the default level is not buried in
// probe traffic.
func TestHealthChecksAreLoggedQuietly(t *testing.T) {
	var out bytes.Buffer
	logger := newOuterAccessLogger(&out, "info")

	outerAccessMu.Lock()
	previous := outerAccessLogger
	outerAccessLogger = logger
	outerAccessMu.Unlock()
	t.Cleanup(func() {
		outerAccessMu.Lock()
		outerAccessLogger = previous
		outerAccessMu.Unlock()
	})

	for _, path := range []string{"/health", "/health/ready"} {
		outerAccessLogFormatter{}.NewLogEntry(httptest.NewRequest(http.MethodGet, path, nil)).
			Write(http.StatusOK, 10, nil, time.Millisecond, nil)
	}
	if out.Len() != 0 {
		t.Errorf("health checks were logged at info: %s", out.String())
	}

	// And an ordinary request still is.
	outerAccessLogFormatter{}.NewLogEntry(httptest.NewRequest(http.MethodGet, "/rest/v1/posts", nil)).
		Write(http.StatusOK, 10, nil, time.Millisecond, nil)
	if out.Len() == 0 {
		t.Error("an ordinary request was not logged")
	}
}

// A log entry with no request cannot describe one, and must not panic trying.
func TestALogEntryWithNoRequest(t *testing.T) {
	entry := &outerLogEntry{}
	entry.Write(http.StatusOK, 0, nil, time.Millisecond, nil)
	entry.Panic("boom", []byte("stack"))
}

// A panic is recorded with the request id, so the line can be tied to the
// request that caused it.
func TestAPanicIsLogged(t *testing.T) {
	var out bytes.Buffer
	logger := newOuterAccessLogger(&out, "debug")

	outerAccessMu.Lock()
	previous := outerAccessLogger
	outerAccessLogger = logger
	outerAccessMu.Unlock()
	t.Cleanup(func() {
		outerAccessMu.Lock()
		outerAccessLogger = previous
		outerAccessMu.Unlock()
	})

	req := httptest.NewRequest(http.MethodGet, "/rest/v1/posts", nil)
	req = req.WithContext(context.WithValue(req.Context(), middleware.RequestIDKey, "req-9"))
	outerAccessLogFormatter{}.NewLogEntry(req).Panic("boom", []byte("stack"))

	if !strings.Contains(out.String(), "req-9") {
		t.Errorf("the request id is missing: %s", out.String())
	}
}

// ─── The app and its assets ───────────────────────────────────────────────────

// The app mount is whatever the deployment configured, and nothing when it
// configured nothing. A mount that exists but points nowhere would answer 502
// for every path the services do not claim.
func TestTheAppMount(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>"), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		cfg     config.Config
		mounted bool
	}{
		"nothing configured":       {config.Config{Mode: "standalone"}, false},
		"a static directory":       {config.Config{Mode: "standalone", AppMode: "static", AppStaticDir: dir}, true},
		"static with no directory": {config.Config{Mode: "standalone", AppMode: "static"}, false},
		"a proxy":                  {config.Config{Mode: "standalone", AppMode: "proxy", AppUpstream: "http://app:3000"}, true},
		"a proxy with no upstream": {config.Config{Mode: "standalone", AppMode: "proxy"}, false},
		"a proxy to a bad URL":     {config.Config{Mode: "standalone", AppMode: "proxy", AppUpstream: "://nonsense"}, false},
		"a mode nobody recognises": {config.Config{Mode: "standalone", AppMode: "carrier-pigeon"}, false},
	} {
		cfg := tc.cfg
		d := depsFor(t, &cfg, &proxy.RouteManifest{Schema: "public"})
		if got := buildApp(d) != nil; got != tc.mounted {
			t.Errorf("%s: mounted = %v, want %v", name, got, tc.mounted)
		}
	}
}

// The Vite HMR proxy is mounted only when a dev server was named, and only when
// the name is a URL that can be reached.
func TestTheViteMount(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg     config.Config
		mounted bool
	}{
		"nothing configured":        {config.Config{Mode: "standalone"}, false},
		"a dev server":              {config.Config{Mode: "standalone", ViteDevURL: "http://localhost:5173"}, true},
		"a URL with no host":        {config.Config{Mode: "standalone", ViteDevURL: "not-a-url"}, false},
		"a URL that will not parse": {config.Config{Mode: "standalone", ViteDevURL: "://nonsense"}, false},
		// Outside proxy mode the app upstream doubles as the dev server, which is
		// what `supatype dev` configures.
		"an app upstream outside proxy mode": {
			config.Config{Mode: "standalone", AppUpstream: "http://localhost:5173"}, true,
		},
		"an app upstream in proxy mode": {
			config.Config{Mode: "standalone", AppMode: "proxy", AppUpstream: "http://localhost:5173"}, false,
		},
	} {
		cfg := tc.cfg
		d := depsFor(t, &cfg, &proxy.RouteManifest{Schema: "public"})
		if got := buildVite(d) != nil; got != tc.mounted {
			t.Errorf("%s: mounted = %v, want %v", name, got, tc.mounted)
		}
	}
}

// ─── Storage ──────────────────────────────────────────────────────────────────

// A storage mount with nowhere to send a request says so, rather than proxying
// to an empty address.
func TestStorageWithNoUpstream(t *testing.T) {
	for name, cfg := range map[string]config.Config{
		"nothing configured":    {Mode: "standalone"},
		"a URL that is not one": {Mode: "standalone", StorageURL: "://nonsense"},
	} {
		c := cfg
		d := depsFor(t, &c, &proxy.RouteManifest{Schema: "public"})

		rec := httptest.NewRecorder()
		buildStorage(d).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/object/public/b/x.png", nil))
		if rec.Code != http.StatusBadGateway {
			t.Errorf("%s: status = %d, want 502", name, rec.Code)
		}
	}
}

// An opted-in local store is served from disk rather than proxied.
func TestLocalStorageIsServedFromDisk(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{Mode: "dev", StorageProvider: "local", StoragePath: dir, StorageAllowLocal: true, JWTSecret: "s"}
	d := depsFor(t, &cfg, &proxy.RouteManifest{Schema: "public"})

	rec := httptest.NewRecorder()
	buildStorage(d).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/bucket", nil))
	// Unauthenticated, so it is refused rather than proxied. The point is that
	// the local handler answered at all.
	if rec.Code == http.StatusBadGateway {
		t.Errorf("the local store proxied instead of serving: %s", rec.Body.String())
	}
}

// ─── The row cap header ───────────────────────────────────────────────────────

// A configured row cap reaches PostgREST as a Prefer header, which is the only
// way it takes effect.
func TestTheRowCapReachesPostgREST(t *testing.T) {
	var seen http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := config.Config{
		Mode:          "standalone",
		PostgRESTURL:  upstream.URL,
		ApiConfigPath: filepath.Join(t.TempDir(), "api.json"),
	}
	d := depsFor(t, &cfg, &proxy.RouteManifest{Schema: "public"})

	api := apiconfig.DefaultApiConfig()
	api.Rest.MaxRows = 25
	if err := d.APIStore.Set(t.Context(), api); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	restProxyHandler(d).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/posts", nil))

	if got := seen.Get("Prefer"); got != "max-rows=25" {
		t.Errorf("Prefer = %q, want the configured cap", got)
	}
	if got := seen.Get("X-Pg-Schema"); got != "public" {
		t.Errorf("X-Pg-Schema = %q", got)
	}
}

// ─── The control plane proxy ──────────────────────────────────────────────────

// The platform proxy is mounted only when it can be built. It used to panic on
// an unparseable URL; refusing to mount is the answer, because the rest of the
// stack is still worth serving.
func TestThePlatformProxyIsNotMountedWhenItCannotBeBuilt(t *testing.T) {
	cfg := config.Config{Mode: "managed", ControlPlaneURL: "://nonsense"}
	d := depsFor(t, &cfg, &proxy.RouteManifest{Schema: "public"})

	if buildPlatform(d) != nil {
		t.Error("a proxy was mounted at an address that will not parse")
	}
}

// ─── Which worker serves a function ───────────────────────────────────────────

// The functions upstream is resolved per request, because a managed deployment
// picks the worker from the calling tenant's manifest. Sending a hook to the
// wrong worker is a 503 on every write to a hooked table.
func TestResolvingTheFunctionsUpstream(t *testing.T) {
	configured := &config.Config{FunctionsWorkerURL: "http://config-worker:9000", DenoPort: "9001"}
	bare := &config.Config{DenoPort: "9001"}

	for name, tc := range map[string]struct {
		cfg      *config.Config
		manifest *proxy.RouteManifest
		fnName   string
		deno     bool
		want     string
		wantErr  bool
	}{
		"the function's own worker wins": {
			configured,
			&proxy.RouteManifest{
				FunctionWorkerURLs: map[string]string{"send": "http://send-worker:8000"},
				FunctionsWorkerURL: "http://tenant-worker:8000",
			},
			"send", false, "http://send-worker:8000", false,
		},
		"then the tenant's worker": {
			configured,
			&proxy.RouteManifest{FunctionsWorkerURL: "http://tenant-worker:8000"},
			"send", false, "http://tenant-worker:8000", false,
		},
		"then the configured worker": {
			configured, &proxy.RouteManifest{}, "send", false, "http://config-worker:9000", false,
		},
		"and the local Deno process last": {
			bare, nil, "send", true, "http://127.0.0.1:9001", false,
		},
		"a named function with no manifest falls through": {
			configured, nil, "send", false, "http://config-worker:9000", false,
		},
		"nowhere to send it": {
			bare, nil, "send", false, "", true,
		},
	} {
		u, err := resolveFunctionsUpstreamURL(tc.cfg, tc.manifest, tc.fnName, tc.deno)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v, wantErr = %v", name, err, tc.wantErr)
			continue
		}
		if err == nil && u.String() != tc.want {
			t.Errorf("%s: upstream = %s, want %s", name, u, tc.want)
		}
	}
}

// The configured worker has to be a whole address. A bare hostname parses as a
// path, so proxying to it would post the request back to the gateway itself.
func TestTheConfiguredWorkerMustBeAWholeAddress(t *testing.T) {
	for name, raw := range map[string]string{
		"no scheme or host":     "worker:8000",
		"a URL that is not one": "://nonsense",
	} {
		if _, err := functionsUpstreamURL(&config.Config{FunctionsWorkerURL: raw}); err == nil {
			t.Errorf("%s: %q was accepted", name, raw)
		}
	}
}

// A hook's own Deployment is registered under its namespaced name, so a project
// may have a hook and a public function sharing a name without one resolving to
// the other's pod.
func TestResolvingAHookUpstream(t *testing.T) {
	cfg := &config.Config{FunctionsWorkerURL: "http://config-worker:9000"}

	manifest := &proxy.RouteManifest{
		FunctionWorkerURLs: map[string]string{
			"hooks/audit": "http://hook-pod:8000/",
			"audit":       "http://public-pod:8000",
		},
	}
	got, err := hookUpstreamURL(cfg, manifest, "audit", false)
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://hook-pod:8000/hooks/audit" {
		t.Errorf("upstream = %s, want the hook's own pod", got)
	}

	// With no entry of its own the hook goes to the project's worker, under the
	// same hooks/ namespace.
	got, err = hookUpstreamURL(cfg, &proxy.RouteManifest{}, "audit", false)
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://config-worker:9000/hooks/audit" {
		t.Errorf("upstream = %s", got)
	}

	// And with no worker anywhere it is an error, not an empty address.
	if _, err := hookUpstreamURL(&config.Config{}, nil, "audit", false); err == nil {
		t.Error("want an error when there is no worker")
	}
}

// The realtime upstream follows the same precedence, one level shorter.
func TestResolvingTheRealtimeUpstream(t *testing.T) {
	configured := &config.Config{RealtimeURL: "http://config-realtime:4000"}

	for name, tc := range map[string]struct {
		cfg      *config.Config
		manifest *proxy.RouteManifest
		want     string
		wantErr  bool
	}{
		"the tenant's own": {configured, &proxy.RouteManifest{RealtimeURL: "http://tenant:4000"}, "http://tenant:4000", false},
		"then the config":  {configured, &proxy.RouteManifest{}, "http://config-realtime:4000", false},
		"and nothing else": {&config.Config{}, nil, "", true},
	} {
		u, err := resolveRealtimeUpstreamURL(tc.cfg, tc.manifest)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v", name, err)
			continue
		}
		if err == nil && u.String() != tc.want {
			t.Errorf("%s: upstream = %s, want %s", name, u, tc.want)
		}
	}
}

func TestTheFirstURLSegment(t *testing.T) {
	for path, want := range map[string]string{
		"/send/mail": "send",
		"send/mail":  "send",
		"/send":      "send",
		"/":          "",
		"":           "",
	} {
		if got := firstURLSegment(path); got != want {
			t.Errorf("firstURLSegment(%q) = %q, want %q", path, got, want)
		}
	}
}

// ─── Invoking a function ──────────────────────────────────────────────────────

// What the invocation proxy does before it forwards anything: hooks are not a
// public endpoint, a tenant that has not enabled functions has none, and an
// upstream that will not resolve is a 502 rather than a panic.
func TestTheFunctionsInvocationProxy(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("the worker answered"))
	}))
	defer worker.Close()

	served := &config.Config{FunctionsWorkerURL: worker.URL}

	for name, tc := range map[string]struct {
		cfg      *config.Config
		manifest *proxy.RouteManifest
		path     string
		want     int
	}{
		"a function is forwarded": {
			served, functionsSwitched(true), "/send", http.StatusOK,
		},
		"a hook is not invocable from outside": {
			served, functionsSwitched(true), "/hooks/audit", http.StatusNotFound,
		},
		"functions off and none configured": {
			&config.Config{}, functionsSwitched(false), "/send", http.StatusNotFound,
		},
		// One rule for every switch (0.9.2): a configured worker is where functions start, and the
		// manifest switching them off wins, as it does for storage and realtime.
		"functions switched off with one configured": {
			served, functionsSwitched(false), "/send", http.StatusNotFound,
		},
		"a configured worker with nothing said is served": {
			served, &proxy.RouteManifest{}, "/send", http.StatusOK,
		},
		"no upstream to resolve": {
			&config.Config{}, functionsSwitched(true), "/send", http.StatusBadGateway,
		},
	} {
		manifest := tc.manifest
		h := functionsInvocationProxy(tc.cfg, func(*http.Request) *proxy.RouteManifest { return manifest }, false)

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("%s: status = %d, want %d (%s)", name, rec.Code, tc.want, rec.Body.String())
		}
	}
}

// Realtime is off unless the tenant turned it on, and a tenant that turned it
// on with nowhere to send it gets a 502.
func TestTheRealtimeInvocationProxy(t *testing.T) {
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer service.Close()

	for name, tc := range map[string]struct {
		cfg      *config.Config
		manifest *proxy.RouteManifest
		want     int
	}{
		"enabled and configured":   {&config.Config{RealtimeURL: service.URL}, &proxy.RouteManifest{Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceRealtime: true})}, http.StatusOK},
		"not enabled":              {&config.Config{RealtimeURL: service.URL}, &proxy.RouteManifest{}, http.StatusNotFound},
		"enabled with no upstream": {&config.Config{}, &proxy.RouteManifest{Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceRealtime: true})}, http.StatusBadGateway},
		// A nil manifest says nothing, so realtime keeps its start value, off, as every switch does (0.9.2).
		"no manifest at all": {&config.Config{RealtimeURL: service.URL}, nil, http.StatusNotFound},
	} {
		manifest := tc.manifest
		h := realtimeInvocationProxy(tc.cfg, func(*http.Request) *proxy.RouteManifest { return manifest })

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/websocket", nil))
		if rec.Code != tc.want {
			t.Errorf("%s: status = %d, want %d", name, rec.Code, tc.want)
		}
	}
}

// ─── Cache headers for the app's assets ───────────────────────────────────────

// A tenant's manifest overrides the deployment's cache policy field by field,
// so a project can pin its own without restating the rest.
func TestTheStaticCachePolicy(t *testing.T) {
	cfg := &config.Config{
		StaticCacheHTML:         "no-store",
		StaticCacheHashedAssets: "max-age=31536000",
		StaticCachePrefixesJSON: `{"/img/":"max-age=60"}`,
	}

	base := staticCacheOpts(cfg, nil)
	if base.HTML != "no-store" || base.HashedAssets != "max-age=31536000" {
		t.Errorf("the configured policy did not survive: %+v", base)
	}
	if base.Prefixes["/img/"] != "max-age=60" {
		t.Errorf("prefixes = %v", base.Prefixes)
	}

	overridden := staticCacheOpts(cfg, &proxy.RouteManifest{
		StaticCacheHTML:         "max-age=5",
		StaticCacheHashedAssets: "max-age=600",
		StaticCachePrefixes:     map[string]string{"/fonts/": "max-age=99"},
	})
	if overridden.HTML != "max-age=5" || overridden.HashedAssets != "max-age=600" {
		t.Errorf("the manifest did not override: %+v", overridden)
	}
	// The manifest's prefixes are merged onto the configured ones rather than
	// replacing them.
	if overridden.Prefixes["/fonts/"] != "max-age=99" || overridden.Prefixes["/img/"] != "max-age=60" {
		t.Errorf("prefixes = %v", overridden.Prefixes)
	}

	// A manifest with prefixes and no configured ones starts a map rather than
	// writing into a nil one.
	fresh := staticCacheOpts(&config.Config{}, &proxy.RouteManifest{
		StaticCachePrefixes: map[string]string{"/img/": "max-age=1"},
	})
	if fresh.Prefixes["/img/"] != "max-age=1" {
		t.Errorf("prefixes = %v", fresh.Prefixes)
	}
}

// Cache policy that will not parse is ignored rather than fatal: the assets are
// still worth serving under the default policy.
func TestUnparseableCachePrefixesAreIgnored(t *testing.T) {
	if got := parseStaticPrefixesJSON("  "); got != nil {
		t.Errorf("blank = %v, want nil", got)
	}
	if got := parseStaticPrefixesJSON("{not json"); got != nil {
		t.Errorf("nonsense = %v, want nil", got)
	}
	if got := parseStaticPrefixesJSON(`{"/a/":"max-age=1"}`); got["/a/"] != "max-age=1" {
		t.Errorf("parsed = %v", got)
	}
}

// A configured worker that is a whole address is used as given.
func TestTheConfiguredWorkerIsUsedAsGiven(t *testing.T) {
	u, err := functionsUpstreamURL(&config.Config{FunctionsWorkerURL: "http://worker:8000"})
	if err != nil {
		t.Fatal(err)
	}
	if u.String() != "http://worker:8000" {
		t.Errorf("upstream = %s", u)
	}
}

// ─── Hooks with nothing configured ────────────────────────────────────────────

// A deployment with no manifest has no hooks and no validators, so a write goes
// straight through. Reading them off a nil manifest would panic on the first
// write instead.
func TestHookedWritesWithNoManifest(t *testing.T) {
	cfg := &config.Config{Mode: "standalone", JWTSecret: "secret"}
	resources, err := data.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resources.Close() })

	d := NewDeps(
		cfg,
		func(*http.Request) *proxy.RouteManifest { return nil },
		nil,
		http.NotFoundHandler(),
		nil,
		"test",
		resources,
		http.NotFoundHandler(),
	)

	var reached bool
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusCreated)
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/posts", strings.NewReader(`{"title":"x"}`))
	newHookMiddleware(d)(next).ServeHTTP(rec, req)

	if !reached {
		t.Errorf("the write did not go through: status = %d (%s)", rec.Code, rec.Body.String())
	}
}

// ─── The access log ───────────────────────────────────────────────────────────

// What a log line says about the request it describes. The tenant is the field
// that makes a managed deployment's log readable at all, and the mode is what
// says which of the four shapes served it.
func TestWhatALogLineSaysAboutARequest(t *testing.T) {
	fields := logrus.Fields{}
	WithOuterAccessLogContext("managed", "")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		describeRequest(fields, r)
	})).ServeHTTP(httptest.NewRecorder(), func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/rest/v1/posts?select=id&limit=1", nil)
		req.Header.Set("X-Supatype-Tenant", "proj-abc")
		return req
	}())

	for key, want := range map[string]string{
		"mode":   "managed",
		"query":  "select=id&limit=1",
		"tenant": "proj-abc",
	} {
		if got, _ := fields[key].(string); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	// And a request with none of them says none of them, rather than three empty
	// columns on every line of a standalone deployment's log.
	bare := logrus.Fields{}
	describeRequest(bare, httptest.NewRequest(http.MethodGet, "/health", nil))
	if len(bare) != 0 {
		t.Errorf("fields = %v, want none", bare)
	}
}

// The previous() callback reads the rows a write is about to change, and it
// reads them from wherever this request's REST traffic goes. Resolving that
// once at startup instead would send a managed tenant's hook to another
// tenant's database.
func TestThePreviousCallbackReadsFromTheTenantsPostgREST(t *testing.T) {
	var seen string
	rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Accept-Profile")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":1}]`))
	}))
	defer rest.Close()

	cfg := &config.Config{Mode: "standalone", ServiceRoleKey: "service-role"}
	d := depsFor(t, cfg, &proxy.RouteManifest{
		Schema:       "app",
		PostgRESTURL: rest.URL,
		Tables:       map[string]proxy.TableMeta{"posts": {PrimaryKey: []string{"id"}}},
	})

	callback := newHookCallback(d)
	if callback == nil {
		t.Fatal("no callback")
	}
	write := httptest.NewRequest(http.MethodPatch, "/posts", nil)
	previous := func(table string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		token := strings.TrimPrefix(callback.Path(write, modelhooks.OpUpdate, table, "id=eq.1"), modelhooks.PreviousPathPrefix)
		callback.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/"+token, nil))
		return rec
	}
	rec := previous("posts")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}

	// The key comes from the tenant's manifest too: a table it records no primaryKey for fails
	// closed rather than falling back to reading the request's filter as the service role.
	if rec := previous("comments"); rec.Code != http.StatusBadGateway {
		t.Errorf("a table with no primaryKey: status = %d, want 502", rec.Code)
	}
	if seen != "app" {
		t.Errorf("the fetch asked for schema %q, want the tenant's", seen)
	}
}

// ─── the platform / project keyspace split ────────────────────────────────────

// NewDeps must carry both clients, because the response cache needs both and for
// different reasons: what it stores belongs to the project, while whether it may
// store anything is read from the tenant config, which is platform state.
func TestDepsCarryBothKeyspaces(t *testing.T) {
	d := depsFor(t, &config.Config{Mode: "standalone"}, nil)
	if d.Cache == nil {
		t.Error("Cache must never be nil")
	}
	if d.PlatformCache == nil {
		t.Error("PlatformCache must never be nil")
	}
}

// With one address configured both fields resolve to the same client, which is
// the self-host and dev shape. A test rather than a comment because this is what
// keeps the pre-split deployment behaving identically.
func TestOneAddressGivesBothHalvesTheSameClient(t *testing.T) {
	d := depsFor(t, &config.Config{Mode: "standalone", KeyspaceAddr: ""}, nil)
	if d.Cache != d.PlatformCache {
		t.Error("with one keyspace configured, both halves should be the same client")
	}
}

// Where the API configuration is kept, and why it is not always the same place.
//
// On a managed pod the file is on the container's own filesystem with no volume mounted for it, so
// every restart brought the process back with the defaults and silently turned the REST response
// cache off for the whole project. The keyspace is durable and reachable from every replica.

func TestAManagedPodKeepsItsAPIConfigInTheKeyspace(t *testing.T) {
	cfg := &config.Config{Mode: "managed", ManagedProjectRef: "abcdef", ApiConfigPath: "/tmp/unused.json"}
	store := apiConfigStore(cfg, keyspacetest.New())

	if _, ok := store.(*apiconfig.KeyspaceStore); !ok {
		t.Fatalf("store = %T, want the durable one", store)
	}
}

func TestDevAndSelfHostKeepTheirAPIConfigInAFile(t *testing.T) {
	// The working directory persists there and is the thing a developer expects to edit.
	for name, cfg := range map[string]*config.Config{
		"no keyspace":    {Mode: "managed", ManagedProjectRef: "abcdef"},
		"not managed":    {Mode: "standalone", ManagedProjectRef: "abcdef"},
		"no project ref": {Mode: "managed"},
	} {
		t.Run(name, func(t *testing.T) {
			var platform keyspace.Client = keyspacetest.New()
			if name == "no keyspace" {
				platform = keyspace.Unavailable()
			}
			if _, ok := apiConfigStore(cfg, platform).(*apiconfig.FileStore); !ok {
				t.Fatalf("store = %T, want the file", apiConfigStore(cfg, platform))
			}
		})
	}
}

func TestANilPlatformClientFallsBackRatherThanPanicking(t *testing.T) {
	// A nil here would take the pod down at boot rather than at first use.
	cfg := &config.Config{Mode: "managed", ManagedProjectRef: "abcdef"}
	if _, ok := apiConfigStore(cfg, nil).(*apiconfig.FileStore); !ok {
		t.Fatal("a nil platform client should fall back to the file")
	}
}

// The cache ceiling reaches the admin API per request, because a multi-tenant pod resolves its
// manifest per request and one map read at mount time would hand every tenant the first one's.

func TestDeclaredCacheComesFromThisRequestsManifest(t *testing.T) {
	yes := true
	d := depsFor(t, &config.Config{Mode: "standalone"}, &proxy.RouteManifest{
		Cache: map[string]proxy.TableCache{"posts": {Enabled: &yes, Rows: &yes}},
	})

	got := d.DeclaredCache(httptest.NewRequest(http.MethodGet, "/", nil))
	if got["posts"].Rows == nil || !*got["posts"].Rows {
		t.Fatalf("declared = %+v, want posts with rows", got)
	}
}

func TestAManifestWithNoCacheDeclarationPermitsNothing(t *testing.T) {
	// Not "no constraint". An absent declaration read as permission would turn a manifest written
	// before this field existed into an open door.
	d := depsFor(t, &config.Config{Mode: "standalone"}, &proxy.RouteManifest{})
	if got := d.DeclaredCache(httptest.NewRequest(http.MethodGet, "/", nil)); len(got) != 0 {
		t.Fatalf("declared = %+v, want nothing", got)
	}
}

func TestDeclaredCacheSurvivesAMissingManifest(t *testing.T) {
	// A nil Deps or a nil ManifestFor takes the pod down at first admin request rather than at
	// boot, which is the worse time to find out.
	var nilDeps *Deps
	if got := nilDeps.DeclaredCache(httptest.NewRequest(http.MethodGet, "/", nil)); got != nil {
		t.Errorf("nil Deps = %+v", got)
	}
	if got := (&Deps{}).DeclaredCache(httptest.NewRequest(http.MethodGet, "/", nil)); got != nil {
		t.Errorf("nil ManifestFor = %+v", got)
	}
	d := depsFor(t, &config.Config{Mode: "standalone"}, nil)
	d.ManifestFor = func(*http.Request) *proxy.RouteManifest { return nil }
	if got := d.DeclaredCache(httptest.NewRequest(http.MethodGet, "/", nil)); got != nil {
		t.Errorf("nil manifest = %+v", got)
	}
}

// functionsSwitched is a manifest that switches functions on or off.
func functionsSwitched(on bool) *proxy.RouteManifest {
	return &proxy.RouteManifest{Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceFunctions: on})}
}

// Under a scoped login the API config is written by its relative name; the keyspace files it
// under the gateway's own tenant.
func TestAScopedPodWritesItsAPIConfigByItsRelativeName(t *testing.T) {
	cfg := &config.Config{Mode: "managed", ManagedProjectRef: "abcdef", ApiConfigPath: "/tmp/unused.json"}
	platform := keyspacetest.New()
	platform.KeyLayout = keyspace.LayoutScoped
	if err := apiConfigStore(cfg, platform).Set(context.Background(), apiconfig.DefaultApiConfig()); err != nil {
		t.Fatal(err)
	}
	if got := platform.Keys(); len(got) != 1 || got[0] != keyspace.KeyAPIConfig {
		t.Errorf("keys = %v, want [%s]", got, keyspace.KeyAPIConfig)
	}
}
