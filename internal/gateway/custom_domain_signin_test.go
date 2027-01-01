package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	jwt "github.com/golang-jwt/jwt/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/auth"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/mcp/appmcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/outerhealth"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/sessioncheck"
)

// The whole sign-in of an MCP client on a verified custom domain, over HTTP: the real app MCP, the
// real gateway and the real auth server on a real database. Only the edge in front of them, which
// routes by path and names the project, is written here. It needs hack/test.env's database.

const (
	signInPlatform = "https://" + testTenant + ".example"
	signInCustom   = "https://app.acme.test"
	signInCallback = "http://127.0.0.1:8912/callback"
	signInVerifier = "a-code-verifier-that-is-long-enough-to-be-used-for-pkce-0123456789"
)

// signInStack is one project: its gateway with auth inside, its app MCP, and the edge.
type signInStack struct {
	edge   *httptest.Server
	auth   *conf.GlobalConfiguration
	db     *storage.Connection
	client *http.Client
}

// signInAuth is the auth server's configuration and database for a project with a custom domain.
func signInAuth(t *testing.T) (*conf.GlobalConfiguration, *storage.Connection) {
	t.Helper()
	requireAuthEnvironment(t)
	cfg, err := conf.LoadGlobalKeepingEnv(authTestConfig)
	if err != nil {
		t.Fatal(err)
	}
	cfg.API.ExternalURL = signInPlatform
	cfg.JWT.Issuer = signInPlatform + "/auth/v1"
	cfg.OAuthServer.Enabled = true
	cfg.OAuthServer.AllowDynamicRegistration = true
	cfg.OAuthServer.AuthorizationPath = signInPlatform + "/oauth/consent"
	cfg.OAuthServer.AllowedResources = []string{signInPlatform + "/mcp/v1", signInCustom + "/mcp/v1"}
	db, err := storage.Dial(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return cfg, db
}

// signInGateway is the project's gateway: auth mounted in it, and a single page app at the root.
func signInGateway(t *testing.T, authCfg *conf.GlobalConfiguration, db *storage.Connection) *httptest.Server {
	t.Helper()
	clearAmbientEnv(t)
	site := t.TempDir()
	if err := os.WriteFile(filepath.Join(site, "index.html"), []byte("<!doctype html><title>app</title>"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Mode: "managed", ManagedProjectRef: testTenant, TenantHMACSecret: testHMACSecret,
		JWTSecret: authCfg.JWT.Secret, JWTAud: "authenticated",
		AppMode: "static", AppStaticDir: site, AppSPAFallback: true,
	}
	withMCPKey(cfg)
	manifest := appManifest()
	srv := httptest.NewServer(buildOuterMux(
		cfg,
		func(*http.Request) *proxy.RouteManifest { return manifest },
		func() outerhealth.ProbeConfig { return outerhealth.ProbeConfigFrom(cfg, manifest, "") },
		auth.NewAPIWithVersion(authCfg, db, "sign-in-test"), nil, "sign-in-test", nil, nil,
		WithAppMCP(&fakeKeys{}, authCfg.JWT.Issuer), WithAppMCPHosts(authCfg.OAuthServer.AllowedResources),
		WithAPIExternalURL(authCfg.API.ExternalURL),
		WithSessionCheck(sessioncheck.New(sessioncheck.DBStore{DB: db}, authCfg.Sessions, time.Now)),
	))
	t.Cleanup(srv.Close)
	return srv
}

// signInMCP is the app MCP as the shared service runs it: the project is named by header, and its
// custom domains are asked of its gateway.
func signInMCP(t *testing.T, gateway string) http.Handler {
	t.Helper()
	up := mcpserver.HTTPUpstream{Keys: mcpserver.FixedGatewayKey(testMCPKey)}
	h, err := appmcp.Handler(appmcp.Deps{
		Tenancy: mcpserver.HeaderTenancy{
			OriginTemplate: "https://{tenant}.example", GatewayTemplate: gateway,
			RequestHosts: appmcp.OriginsSource(up, nil),
		},
		Verify: up, Data: up, Audit: discardAudit{}, Limits: appmcp.DefaultLimits(), LineWait: proxy.AppMCPLineWait,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// newSignInStack puts the edge in front: the app MCP's two paths go to it, everything else to the
// gateway, each with the headers that name the project and the host the client asked for.
func newSignInStack(t *testing.T) *signInStack {
	t.Helper()
	authCfg, db := signInAuth(t)
	gateway := signInGateway(t, authCfg, db)
	mcp := signInMCP(t, gateway.URL)
	target, err := url.Parse(gateway.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := &signInStack{auth: authCfg, db: db}
	s.edge = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(modes.TenantHeader, testTenant)
		r.Header.Set(modes.TenantSigHeader, tenantSig(testTenant, testHMACSecret))
		r.Header.Set("X-Forwarded-Host", r.Host)
		if r.URL.Path == appmcp.Path || strings.HasPrefix(r.URL.Path, appmcp.MetadataPath) {
			// The SDK's rebinding guard refuses a foreign Host on a loopback listener, which only a test server is.
			mcp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, nil)))
			return
		}
		r.URL.Scheme, r.URL.Host, r.RequestURI = target.Scheme, target.Host, ""
		forward(w, r)
	}))
	t.Cleanup(s.edge.Close)
	s.client = &http.Client{
		Transport:     toEdge(s.edge.URL),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       30 * time.Second,
	}
	return s
}

func forward(w http.ResponseWriter, r *http.Request) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for name, values := range resp.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// toEdge sends a request for any public address to the edge, keeping the host it was for.
type toEdge string

func (e toEdge) RoundTrip(r *http.Request) (*http.Response, error) {
	target, err := url.Parse(string(e))
	if err != nil {
		return nil, err
	}
	out := r.Clone(r.Context())
	out.Host = r.URL.Host
	out.URL.Scheme, out.URL.Host = target.Scheme, target.Host
	return http.DefaultTransport.RoundTrip(out)
}

// call sends one request and returns the response with its body read.
func (s *signInStack) call(t *testing.T, method, address, contentType, body, bearer string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, address, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(raw)
}

// json sends one request, wants status, and decodes the answer into out.
func (s *signInStack) json(t *testing.T, status int, out any, method, address, contentType, body, bearer string) {
	t.Helper()
	resp, raw := s.call(t, method, address, contentType, body, bearer)
	if resp.StatusCode != status {
		t.Fatalf("%s %s: status %d %s, want %d", method, address, resp.StatusCode, raw, status)
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		t.Fatalf("%s %s: not JSON: %s", method, address, raw)
	}
}

type signInDiscovery struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	RegistrationEndpoint  string   `json:"registration_endpoint"`
	Methods               []string `json:"code_challenge_methods_supported"`
	Scopes                []string `json:"scopes_supported"`
}

// discover follows the 401 of /mcp/v1 to the resource's metadata and then the auth server's.
func (s *signInStack) discover(t *testing.T) signInDiscovery {
	t.Helper()
	resp, _ := s.call(t, http.MethodPost, signInCustom+"/mcp/v1", "application/json", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "")
	challenge := resp.Header.Get("WWW-Authenticate")
	metadata := signInCustom + "/.well-known/oauth-protected-resource/mcp/v1"
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(challenge, `resource_metadata="`+metadata+`"`) ||
		!strings.Contains(challenge, `scope="mcp:read mcp:write"`) {
		t.Fatalf("no token: status %d, challenge %q", resp.StatusCode, challenge)
	}
	var resource struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
		Scopes   []string `json:"scopes_supported"`
	}
	for _, address := range []string{metadata + "/", metadata} {
		s.json(t, http.StatusOK, &resource, http.MethodGet, address, "", "", "")
		if resource.Resource != signInCustom+"/mcp/v1" || !slices.Equal(resource.Servers, []string{signInCustom + "/auth/v1"}) {
			t.Fatalf("%s: %+v", address, resource)
		}
	}
	var doc signInDiscovery
	s.json(t, http.StatusOK, &doc, http.MethodGet, signInCustom+"/.well-known/oauth-authorization-server/auth/v1", "", "", "")
	if doc.Issuer != signInCustom+"/auth/v1" || !slices.Equal(doc.Methods, []string{"S256"}) {
		t.Fatalf("authorization server metadata: %+v", doc)
	}
	mcpScopes := slices.DeleteFunc(slices.Clone(doc.Scopes), func(scope string) bool { return !strings.HasPrefix(scope, "mcp:") })
	if !slices.Equal(mcpScopes, resource.Scopes) {
		t.Fatalf("MCP scopes of the auth server %v, of the resource %v", mcpScopes, resource.Scopes)
	}
	return doc
}

// register is the client registering itself.
func (s *signInStack) register(t *testing.T, doc signInDiscovery) string {
	t.Helper()
	var out struct {
		ClientID string `json:"client_id"`
	}
	s.json(t, http.StatusCreated, &out, http.MethodPost, doc.RegistrationEndpoint, "application/json",
		`{"client_name":"sign-in test","redirect_uris":["`+signInCallback+`"],"token_endpoint_auth_method":"none"}`, "")
	return out.ClientID
}

// authorize asks for a code and returns the authorization the person is sent to approve.
func (s *signInStack) authorize(t *testing.T, doc signInDiscovery, clientID string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(signInVerifier))
	q := url.Values{
		"client_id": {clientID}, "redirect_uri": {signInCallback}, "response_type": {"code"}, "state": {"st"},
		"resource": {signInCustom + "/mcp/v1"}, "scope": {"mcp:read mcp:write"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}
	resp, raw := s.call(t, http.MethodGet, doc.AuthorizationEndpoint+"?"+q.Encode(), "", "", "")
	page, err := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || err != nil || page.Query().Get("authorization_id") == "" {
		t.Fatalf("authorize: status %d %s %s", resp.StatusCode, resp.Header.Get("Location"), raw)
	}
	return page.Query().Get("authorization_id")
}

// signInPerson is a confirmed user of the project, signed in with their password.
func (s *signInStack) signInPerson(t *testing.T) string {
	t.Helper()
	email := "signin-" + uuid.Must(uuid.NewV4()).String() + "@example.com"
	user, err := models.NewUser("", email, "password123", "authenticated", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.db.Destroy(user) })
	if err := user.Confirm(s.db); err != nil {
		t.Fatal(err)
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	s.json(t, http.StatusOK, &out, http.MethodPost, signInCustom+"/auth/v1/token?grant_type=password", "application/json",
		`{"email":"`+email+`","password":"password123"}`, "")
	return out.AccessToken
}

// consent reads the request as the consent screen does, approves it, and returns the code.
func (s *signInStack) consent(t *testing.T, doc signInDiscovery, authorization, person string) string {
	t.Helper()
	base := signInCustom + "/auth/v1/oauth/authorizations/" + authorization
	var shown struct {
		Scope string `json:"scope"`
	}
	s.json(t, http.StatusOK, &shown, http.MethodGet, base, "", "", person)
	if shown.Scope != "mcp:read mcp:write" {
		t.Fatalf("the consent screen shows %q", shown.Scope)
	}
	var out struct {
		RedirectURL string `json:"redirect_url"`
	}
	s.json(t, http.StatusOK, &out, http.MethodPost, base+"/consent", "application/json", `{"action":"approve"}`, person)
	back, err := url.Parse(out.RedirectURL)
	if err != nil || back.Query().Get("iss") != doc.Issuer || back.Query().Get("state") != "st" {
		t.Fatalf("redirect to the client: %s", out.RedirectURL)
	}
	return back.Query().Get("code")
}

// exchange swaps the code for the app access token and checks who it names.
func (s *signInStack) exchange(t *testing.T, doc signInDiscovery, clientID, code string) string {
	t.Helper()
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {signInVerifier},
		"redirect_uri": {signInCallback}, "client_id": {clientID}, "resource": {signInCustom + "/mcp/v1"},
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	s.json(t, http.StatusOK, &out, http.MethodPost, doc.TokenEndpoint, "application/x-www-form-urlencoded", form.Encode(), "")
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(out.AccessToken, claims); err != nil {
		t.Fatal(err)
	}
	audience, _ := claims.GetAudience()
	// The project's own issuer on every domain, because the project's services check it.
	if claims["iss"] != s.auth.JWT.Issuer || !slices.Contains(audience, signInCustom+"/mcp/v1") {
		t.Fatalf("access token iss %v aud %v", claims["iss"], audience)
	}
	return out.AccessToken
}

// listTools is an MCP client using the token on the custom domain.
func (s *signInStack) listTools(t *testing.T, token string) []*sdk.Tool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := &http.Client{Transport: bearerOver{token: token, next: s.client.Transport}}
	session, err := sdk.NewClient(&sdk.Implementation{Name: "sign-in-test", Version: "1"}, nil).Connect(ctx,
		&sdk.StreamableClientTransport{Endpoint: signInCustom + "/mcp/v1", HTTPClient: client, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatalf("/mcp/v1 refused the token: %v", err)
	}
	defer func() { _ = session.Close() }()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	return tools.Tools
}

type bearerOver struct {
	token string
	next  http.RoundTripper
}

func (b bearerOver) RoundTrip(r *http.Request) (*http.Response, error) {
	out := r.Clone(r.Context())
	out.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(out)
}

func TestAnMCPClientSignsInOnACustomDomain(t *testing.T) {
	s := newSignInStack(t)
	doc := s.discover(t)
	clientID := s.register(t, doc)
	authorization := s.authorize(t, doc, clientID)
	code := s.consent(t, doc, authorization, s.signInPerson(t))
	token := s.exchange(t, doc, clientID, code)
	if tools := s.listTools(t, token); len(tools) == 0 {
		t.Fatal("the signed in client is offered no tools")
	}
}

// Beside a single page app, the discovery addresses nothing answers are a plain JSON 404.
func TestUnknownDiscoveryAddressesOnACustomDomainAreNotTheApp(t *testing.T) {
	s := newSignInStack(t)
	for _, path := range []string{
		"/.well-known/oauth-protected-resource", "/.well-known/oauth-authorization-server", "/.well-known/openid-configuration",
	} {
		resp, body := s.call(t, http.MethodGet, signInCustom+path, "", "", "")
		if resp.StatusCode != http.StatusNotFound || resp.Header.Get("Content-Type") != "application/json" {
			t.Errorf("GET %s: status %d %s %s, want a JSON 404", path, resp.StatusCode, resp.Header.Get("Content-Type"), body)
		}
	}
}
