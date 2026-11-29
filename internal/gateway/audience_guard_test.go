package gateway

import (
	"net/http"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
)

const testMCPKey = "behaviour-lock-mcp-gateway-key"

func withMCPKey(c *config.Config) { c.MCPGatewayKey = config.Secret(testMCPKey) }

// mcpToken is what the project's auth issues an MCP client: the MCP resource as the only audience.
// It carries the legacy admin claim so the rig, which has no membership table, admits it to Studio.
func mcpToken(t *testing.T) string {
	return signedClaims(t, `{"sub":"admin-user","role":"authenticated","aud":"https://proj-abc.example/mcp",`+
		`"app_metadata":{"role":"admin"},"exp":`+itoa(int(time.Now().Add(time.Hour).Unix()))+`}`)
}

func sessionToken(t *testing.T) string {
	return signedClaims(t, `{"sub":"admin-user","role":"authenticated","aud":"authenticated",`+
		`"app_metadata":{"role":"admin"},"exp":`+itoa(int(time.Now().Add(time.Hour).Unix()))+`}`)
}

// asMCP sends token as the bearer, acting as Studio, with a proof under key for this exact request.
func asMCP(token, key string) func(*http.Request) {
	return func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Supatype-Acting-Mode", "studio")
		call := mcpproof.Call{Method: req.Method, Target: req.URL.RequestURI(), Tenant: req.Header.Get(modes.TenantHeader), Token: token}
		req.Header.Set(mcpproof.Header, mcpproof.Sign(key, call, time.Now()))
	}
}

func assertAudienceRefused(t *testing.T, r *rig, name, method, target string, mutate func(*http.Request)) {
	t.Helper()
	rec := r.do(method, target, mutate)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "token_audience") {
		t.Errorf("%s: status %d %s, want 401 token_audience", name, rec.Code, rec.Body.String())
	}
	if got, ok := r.lastHit(); ok {
		t.Errorf("%s: reached %s", name, got.upstream)
	}
}

// Outside the MCP's routes an MCP token is refused wherever it travels, proof or not: the data API
// (PostgREST), the auth API (/auth/v1/user), storage, functions, GraphQL and Studio's other APIs.
func TestAnMCPTokenIsRefusedOutsideTheMCPRoutes(t *testing.T) {
	token := mcpToken(t)
	targets := []string{
		"/rest/v1/posts", "/auth/v1/user", "/storage/v1/object/b/k", "/functions/v1/echo",
		"/graphql/v1", "/studio/schema", "/studio/proxy/storage/v1/object/b/k", "/studio/proxy/auth/v1/user",
	}
	for _, target := range targets {
		r := newRig(t, "dev", withMCPKey)
		assertAudienceRefused(t, r, "bearer "+target, http.MethodGet, target, asMCP(token, testMCPKey))
		r = newRig(t, "dev", withMCPKey)
		assertAudienceRefused(t, r, "apikey "+target, http.MethodGet, target, func(req *http.Request) {
			req.Header.Set("apikey", token)
		})
	}
}

// On the Studio proxy, the route the MCP's data calls take, an MCP token needs a valid proof for the
// exact call under this project's key.
func TestAnMCPTokenOnTheStudioProxyNeedsTheProof(t *testing.T) {
	token := mcpToken(t)
	const target = "/studio/proxy/rest/v1/posts?select=id"
	refusals := map[string]func(*http.Request){
		"no proof": func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Supatype-Acting-Mode", "studio")
		},
		"another project's key": asMCP(token, "another-projects-key"),
		"a proof for another call": func(req *http.Request) {
			asMCP(token, testMCPKey)(req)
			req.URL.RawQuery = "select=*"
		},
	}
	for name, mutate := range refusals {
		assertAudienceRefused(t, newRig(t, "dev", withMCPKey), name, http.MethodGet, target, mutate)
	}
	assertAudienceRefused(t, newRig(t, "dev"), "no key on the gateway", http.MethodGet, target, asMCP(token, ""))
}

// With the proof the MCP's data call is served, and what reaches PostgREST is the Studio token the
// gateway minted, naming the user audience PostgREST's jwt-aud accepts.
func TestAnMCPTokenWithTheProofReachesTheData(t *testing.T) {
	r := newRig(t, "dev", withMCPKey)
	rec := r.do(http.MethodGet, "/studio/proxy/rest/v1/posts?select=id", asMCP(mcpToken(t), testMCPKey))
	got, ok := r.lastHit()
	if rec.Code != http.StatusOK || !ok || got.upstream != "postgrest" {
		t.Fatalf("status %d (%s), reached %v", rec.Code, rec.Body.String(), ok)
	}
	claims := jwt.MapClaims{}
	minted := strings.TrimPrefix(got.header.Get("Authorization"), "Bearer ")
	if _, _, err := jwt.NewParser().ParseUnverified(minted, claims); err != nil {
		t.Fatal(err)
	}
	if aud, _ := claims.GetAudience(); len(aud) != 1 || aud[0] != "authenticated" {
		t.Fatalf("minted token aud %v, want [authenticated]", aud)
	}
}

func TestAnMCPTokenWithTheProofIsVerified(t *testing.T) {
	r := newRig(t, "dev", withMCPKey)
	if rec := r.do(http.MethodGet, "/studio/auth/verify", asMCP(mcpToken(t), testMCPKey)); rec.Code != http.StatusOK {
		t.Fatalf("verify: status %d %s", rec.Code, rec.Body.String())
	}
	r = newRig(t, "dev", withMCPKey)
	if rec := r.do(http.MethodGet, "/studio/auth/verify", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+mcpToken(t))
	}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("verify without proof: status %d, want 401", rec.Code)
	}
}

// A session token is judged as a session whether or not a proof header rides along.
func TestASessionTokenIsUnaffected(t *testing.T) {
	token := sessionToken(t)
	for name, mutate := range map[string]func(*http.Request){
		"plain": func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Supatype-Acting-Mode", "studio")
		},
		"with a proof header": asMCP(token, testMCPKey),
	} {
		r := newRig(t, "dev", withMCPKey)
		rec := r.do(http.MethodGet, "/studio/proxy/rest/v1/posts", mutate)
		if got, ok := r.lastHit(); rec.Code != http.StatusOK || !ok || got.upstream != "postgrest" {
			t.Errorf("%s: status %d (%s), reached %v", name, rec.Code, rec.Body.String(), ok)
		}
	}
	r := newRig(t, "dev")
	if rec := r.do(http.MethodGet, "/rest/v1/posts", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
	}); rec.Code != http.StatusOK {
		t.Errorf("data API: status %d", rec.Code)
	}
}

func TestTheMCPRoutes(t *testing.T) {
	yes := [][2]string{
		{"GET", "/studio/auth/verify"}, {"GET", "/studio/models"}, {"POST", "/admin/preview-links"},
		{"GET", "/studio/proxy/rest/v1/posts"}, {"POST", "/studio/proxy/rest/v1/rpc/publish"},
	}
	no := [][2]string{
		{"POST", "/studio/auth/verify"}, {"GET", "/admin/preview-links"}, {"DELETE", "/admin/preview-links/x"},
		{"GET", "/studio/proxy/rest/v1/../../auth/v1/user"}, {"GET", "/studio/proxy/storage/v1/object/b"},
		{"GET", "/studio/schema"}, {"GET", "/rest/v1/posts"},
	}
	for _, c := range yes {
		if !isMCPRoute(c[0], c[1]) {
			t.Errorf("%s %s should be an MCP route", c[0], c[1])
		}
	}
	for _, c := range no {
		if isMCPRoute(c[0], c[1]) {
			t.Errorf("%s %s should not be an MCP route", c[0], c[1])
		}
	}
}

// Only the project's own tokens are judged. A function or the app may take a JWT another service
// issued (a webhook's, an identity provider's), which names that service's audience and is signed
// with its key; it passes untouched, as before.
func TestAnotherServicesTokenPassesUntouched(t *testing.T) {
	vendor, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "x", "aud": "https://vendor.example"}).
		SignedString([]byte("the-vendors-own-key"))
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, "dev")
	rec := r.do(http.MethodPost, "/functions/v1/echo", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+vendor)
	})
	if got, ok := r.lastHit(); rec.Code != http.StatusOK || !ok || got.upstream != "functions" {
		t.Fatalf("status %d (%s), reached %v", rec.Code, rec.Body.String(), ok)
	}
}
