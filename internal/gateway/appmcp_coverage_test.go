package gateway

import (
	"context"
	"errors"
	"github.com/supatype/server/internal/customhost"
	"github.com/supatype/server/internal/jwtsecret"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
)

// These cover the app MCP's edges without a database or a rig: each is a function judged on its own
// inputs.

func TestAMintFailureIsRefusedForAWrongRoleAndUnavailableOtherwise(t *testing.T) {
	cases := map[string]struct {
		err  error
		code int
		text string
	}{
		"a role the app MCP does not serve": {studioauth.ErrAppMCPRole, http.StatusForbidden, "role_not_allowed"},
		"a signing failure":                 {errors.New("sign failed"), http.StatusServiceUnavailable, "mint_failed"},
	}
	for name, tc := range cases {
		rec := httptest.NewRecorder()
		writeMintFailure(rec, tc.err)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.text) {
			t.Errorf("%s = %d %s, want %d %s", name, rec.Code, rec.Body, tc.code, tc.text)
		}
		if strings.Contains(rec.Body.String(), "sign failed") {
			t.Errorf("%s: the cause leaked to the caller: %s", name, rec.Body)
		}
	}
}

func TestForwardSetsTheAnonKeyWhenOneIsConfiguredAndDropsTheCallersWhenNot(t *testing.T) {
	claims := jwt.MapClaims{"sub": "u1", "role": studioauth.AppMCPRole, "scope": "mcp:read"}
	for name, anon := range map[string]string{"with an anon key": "anon-key", "without": ""} {
		a := &appMCP{secret: "s3cret-s3cret-s3cret-s3cret-s3", verify: jwtsecret.Just("s3cret-s3cret-s3cret-s3cret-s3"), wantAud: "authenticated", anonKey: anon, now: time.Now}
		r := httptest.NewRequest(http.MethodGet, "/rest/v1/task", nil)
		r.Header.Set("apikey", "whatever-the-caller-sent")
		out, err := a.forward(r, appCaller{claims: claims}, &dataCall{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := out.Header.Get("apikey"); got != anon {
			t.Errorf("%s: apikey = %q, want %q", name, got, anon)
		}
		if !strings.HasPrefix(out.Header.Get("Authorization"), "Bearer ") || out.Header.Get("Authorization") == "Bearer "+r.Header.Get("Authorization") {
			t.Errorf("%s: the minted token was not put in place of the caller's", name)
		}
	}
	a := &appMCP{secret: "s", verify: jwtsecret.Just("s"), now: time.Now}
	if _, err := a.forward(httptest.NewRequest(http.MethodGet, "/", nil), appCaller{claims: jwt.MapClaims{"role": studioauth.AppMCPRole, "f": func() {}}}, &dataCall{}); err == nil {
		t.Fatal("claims that cannot be signed were forwarded")
	}
}

func TestAnUnreadableQueryIsRefusedAsInvalid(t *testing.T) {
	model := appManifest().MCPApp.Models[0]
	if _, ref := checkAppQuery("title=%zz", model, true); ref == nil || ref.code != "invalid_query" || ref.status != http.StatusBadRequest {
		t.Fatalf("ref = %+v, want invalid_query", ref)
	}
}

func TestAWriteBodyIsRead_OnlyWhenItIsJSONUnderTheCap(t *testing.T) {
	withBody := func(contentType, body string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/rest/v1/task", strings.NewReader(body))
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		return r
	}
	if _, ref := readAppBody(withBody("text/plain", `{"a":1}`)); ref == nil || ref.code != "invalid_body" {
		t.Errorf("a non-JSON content type was read: %+v", ref)
	}
	noBody := &http.Request{Header: http.Header{}}
	if _, ref := readAppBody(noBody); ref == nil || ref.code != "invalid_body" {
		t.Errorf("a request with no body was read: %+v", ref)
	}
	if _, ref := readAppBody(withBody("", ``)); ref == nil {
		t.Error("an empty body was read")
	}
	if _, ref := readAppBody(withBody("", strings.Repeat("a", maxAppBody+1))); ref == nil {
		t.Error("a body over the cap was read")
	}
	if raw, ref := readAppBody(withBody("application/json; charset=utf-8", `{"a":1}`)); ref != nil || string(raw) != `{"a":1}` {
		t.Errorf("raw = %q, ref = %+v", raw, ref)
	}
}

func TestBodyRowsTakesAListOnlyWhereACreateAllowsOne(t *testing.T) {
	list := []byte(`[{"a":1},{"a":2}]`)
	if rows, ok := bodyRows(list, true); !ok || len(rows) != 2 {
		t.Fatalf("a create refused its list: %v %v", rows, ok)
	}
	if _, ok := bodyRows(list, false); ok {
		t.Fatal("an update took a list of rows")
	}
	for name, raw := range map[string]string{"an empty list": `[]`, "a null row": `[null]`, "a scalar": `7`, "two objects": `{"a":1}{"b":2}`} {
		if _, ok := bodyRows([]byte(raw), true); ok {
			t.Errorf("%s was taken as rows", name)
		}
	}
}

func TestPlainIdentifier(t *testing.T) {
	for in, want := range map[string]bool{"": false, "title": true, "_x1": true, "1x": false, "a-b": false, "a b": false} {
		if got := plainIdentifier(in); got != want {
			t.Errorf("plainIdentifier(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestTheKeyExchangeLimiterMakesRoomByDroppingIdleClientsThenStartsOver(t *testing.T) {
	now := time.Now()
	c := newClientLimiter(5, time.Second)
	for i := range maxLimitedClients {
		c.clients[strconv.Itoa(i)] = &clientLimit{seen: now.Add(-2 * limiterIdle)}
	}
	if !c.allow("newcomer", now) {
		t.Fatal("a new client was refused")
	}
	if len(c.clients) != 1 {
		t.Fatalf("%d clients after idle ones were dropped, want only the newcomer", len(c.clients))
	}

	for i := range maxLimitedClients {
		c.clients[strconv.Itoa(i)] = &clientLimit{seen: now}
	}
	if !c.allow("another", now) {
		t.Fatal("a new client was refused when the table was full of live ones")
	}
	if len(c.clients) != 1 {
		t.Fatalf("%d clients, want the table to start over with only the newcomer", len(c.clients))
	}
}

func TestKeyClientIsTheNamedAddressElseTheCallsOwn(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/app-mcp/auth/key", nil)
	r.RemoteAddr = "no-port-here"
	if got := keyClient(r); got != "no-port-here" {
		t.Fatalf("keyClient = %q, want the address as it is when it has no port", got)
	}
	r.RemoteAddr = "10.1.2.3:4567"
	if got := keyClient(r); got != "10.1.2.3" {
		t.Fatalf("keyClient = %q", got)
	}
}

func TestAStoredKeyRowBecomesAKeyOrAnError(t *testing.T) {
	role, email, meta := "authenticated", "u@example.com", `{"provider":"email"}`
	key, err := mcpKeyRow{ID: "k1", UserID: "u1", Scopes: `["mcp:read","mcp:write"]`, Role: &role, Email: &email, AppMetadata: &meta}.key()
	if err != nil || key.ID != "k1" || key.UserID != "u1" || key.Role != role || key.Email != email ||
		len(key.Scopes) != 2 || key.AppMetadata["provider"] != "email" {
		t.Fatalf("key = %+v, %v", key, err)
	}
	bare, err := mcpKeyRow{ID: "k2", UserID: "u2", Scopes: `["mcp:read"]`}.key()
	if err != nil || bare.Role != "" || bare.Email != "" || bare.AppMetadata != nil {
		t.Fatalf("an owner with no role, email or metadata gave %+v, %v", bare, err)
	}
	badMeta := "{"
	for name, row := range map[string]mcpKeyRow{
		"unreadable scopes":   {Scopes: `not json`},
		"unreadable metadata": {Scopes: `["mcp:read"]`, AppMetadata: &badMeta},
	} {
		if _, err := row.key(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// errKeys is a key table whose lookup fails, or finds a revoked key.
type errKeys struct {
	key MCPKey
	err error
}

func (e errKeys) UseKey(context.Context, []byte, time.Time) (MCPKey, error) { return e.key, e.err }

func TestUseKeyAnswersAnUnavailableTableAndARevokedKeyDifferently(t *testing.T) {
	raw := mcpKeyPrefix + strings.Repeat("a", 40)
	r := httptest.NewRequest(http.MethodPost, "/app-mcp/auth/key", nil)
	revoked := time.Now()

	down := &appMCP{keys: errKeys{err: errors.New("db down")}, now: time.Now}
	if _, ref := down.useKey(r, raw); ref == nil || ref.status != http.StatusServiceUnavailable || ref.code != "keys_unavailable" {
		t.Errorf("a failing table: ref = %+v, want 503 keys_unavailable", ref)
	}
	gone := &appMCP{keys: errKeys{key: MCPKey{ID: "k", RevokedAt: &revoked}}, now: time.Now}
	if _, ref := gone.useKey(r, raw); ref == nil || ref.status != http.StatusUnauthorized || ref.code != "invalid_key" {
		t.Errorf("a revoked key: ref = %+v, want 401 invalid_key", ref)
	}
	live := &appMCP{keys: errKeys{key: MCPKey{ID: "k"}}, now: time.Now}
	if key, ref := live.useKey(r, raw); ref != nil || key.ID != "k" {
		t.Errorf("a live key: %+v %+v", key, ref)
	}
	if _, ref := live.useKey(r, "not-a-key"); ref == nil || ref.code != "invalid_key" {
		t.Errorf("a string that is not shaped like a key: %+v", ref)
	}
}

func TestResourceForAKeyWithNoNamedResourceIsTheIssuersOwn(t *testing.T) {
	cases := []struct {
		issuer string
		want   string
		ok     bool
	}{
		{"https://proj.example/auth/v1", "https://proj.example/mcp/v1", true},
		{"https://proj.example/elsewhere", "", false},
		{"/auth/v1", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := (&appMCP{issuer: tc.issuer}).resourceFor("")
		if got != tc.want || ok != tc.ok {
			t.Errorf("issuer %q: resourceFor = %q, %v; want %q, %v", tc.issuer, got, ok, tc.want, tc.ok)
		}
	}
}

func TestIsAppResourceNeedsTheAppPathAndASafeScheme(t *testing.T) {
	cases := map[string]bool{
		"https://proj.example/mcp/v1":      true,
		"http://localhost/mcp/v1":          true,
		"http://127.0.0.1:8000/mcp/v1":     true,
		"http://proj.example/mcp/v1":       false,
		"ftp://proj.example/mcp/v1":        false,
		"https://proj.example/mcp":         false,
		"https://proj.example/mcp/v1?x=1":  false,
		"https://proj.example/mcp/v1#frag": false,
		"https://u:p@proj.example/mcp/v1":  false,
		"https:///mcp/v1":                  false,
		"http://[bad/mcp/v1":               false,
	}
	for in, want := range cases {
		if got := customhost.IsAppResource(in); got != want {
			t.Errorf("isAppResource(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestAppOriginsAreListedOncePerOriginAndNeverTheIssuers(t *testing.T) {
	got := customhost.Origins([]string{
		"https://app.acme.test/mcp/v1", "https://APP.acme.test:443/mcp/v1/", "https://proj.example/mcp/v1",
		"https://other.test/mcp", "junk",
	}, "https://proj.example/auth/v1")
	if len(got) != 1 || got[0] != "https://app.acme.test" {
		t.Fatalf("origins = %v, want only app.acme.test once", got)
	}
}

func TestTheAppMCPIsBuiltOnceAndShared(t *testing.T) {
	cfg := &config.Config{Mode: "standalone", JWTSecret: "secret"}
	resources, err := data.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resources.Close() })
	d := &Deps{Config: cfg, ManifestFor: func(*http.Request) *proxy.RouteManifest { return nil }}
	first := d.appMCP()
	if first == nil || d.appMCP() != first {
		t.Fatal("the app MCP was built again instead of shared")
	}
}

func TestAnAudienceIsReadAsForeignOnlyFromAWellFormedToken(t *testing.T) {
	own := map[string]struct{}{"https://proj.example": {}}
	sign := func(aud any) string {
		s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"aud": aud}).SignedString([]byte("k"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	cases := map[string]struct {
		token string
		want  mcpResource
	}{
		"not a JWT":                       {"junk", resourceStudio},
		"audiences that are not URLs":     {sign([]string{"http://[bad", "urn:no-host"}), resourceStudio},
		"the app resource of the project": {sign([]string{"https://proj.example/mcp/v1"}), resourceApp},
		"the app resource of a stranger":  {sign([]string{"https://evil.example/mcp/v1"}), resourceAmbiguous},
		"the studio resource":             {sign([]string{"https://proj.example/mcp"}), resourceStudio},
		"both surfaces":                   {sign([]string{"https://proj.example/mcp/v1", "https://proj.example/mcp"}), resourceAmbiguous},
	}
	for name, tc := range cases {
		if got := mcpResourceOf(tc.token, own); got != tc.want {
			t.Errorf("%s: mcpResourceOf = %v, want %v", name, got, tc.want)
		}
	}
}

func TestTheKeyExchangeIsAnAppMCPRouteForPostOnly(t *testing.T) {
	if !isAppMCPRoute(http.MethodPost, "/app-mcp/auth/key") {
		t.Error("POST /app-mcp/auth/key is the app MCP's key exchange")
	}
	if isAppMCPRoute(http.MethodGet, "/app-mcp/auth/key") {
		t.Error("GET /app-mcp/auth/key is not a route of the app MCP")
	}
}

func TestAForeignTokenOutsideTheBearerHeaderIsNeverAProvenCall(t *testing.T) {
	g := tokenGuard{app: &appMCP{origins: map[string]struct{}{}}, now: time.Now}
	r := httptest.NewRequest(http.MethodGet, "/rest/v1/task", nil)
	r.Header.Set("apikey", "some.foreign.token")
	if bearer, _, verdict := g.judgeMCPCall(r); verdict != callNotMCP || bearer != "" {
		t.Fatalf("a call with no bearer was judged %v: %q", verdict, bearer)
	}
}

// A publish on a model with a before-change hook reads the draft as the caller, from the project's
// PostgREST, before it asks the hook anything.
func TestTheHookMiddlewareReadsTheDraftFromTheProjectsPostgREST(t *testing.T) {
	var seen *http.Request
	rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Clone(r.Context())
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(rest.Close)

	cfg := &config.Config{Mode: "standalone", JWTSecret: "secret"}
	resources, err := data.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resources.Close() })
	manifest := &proxy.RouteManifest{
		Schema: "public", PostgRESTURL: rest.URL,
		Hooks: map[string]proxy.TableHooks{"posts": {"beforeChange": proxy.HookConfig{Function: "moderate"}}},
	}
	d := NewDeps(cfg, func(*http.Request) *proxy.RouteManifest { return manifest }, nil, http.NotFoundHandler(), nil, "test", resources, http.NotFoundHandler())

	var reached bool
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached = true })
	req := httptest.NewRequest(http.MethodPost, "/rpc/publish", strings.NewReader(`{"model_table":"posts","record_id":"p1"}`))
	req.Header.Set("Content-Profile", "supatype")
	req.Header.Set("Authorization", "Bearer caller-token")
	newHookMiddleware(d)(next).ServeHTTP(httptest.NewRecorder(), req)

	if seen == nil || seen.URL.Path != "/posts_versions" || seen.Header.Get("Authorization") != "Bearer caller-token" {
		t.Fatalf("PostgREST saw %+v, want the caller's read of posts_versions", seen)
	}
	// No version visible to the caller is for the function to refuse, so the call goes on.
	if !reached {
		t.Fatal("a publish with no visible draft was stopped before the function that judges it")
	}
}
