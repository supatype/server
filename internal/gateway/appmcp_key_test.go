package gateway

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/proxy"
)

const testAPIKey = "stmcp_" + "0123456789abcdefghijklmnopqrstuvwxyzABCD"

func postKey(a *appRig, body string, mutate ...func(*http.Request)) (int, map[string]any) {
	rec := a.do(http.MethodPost, "/app-mcp/auth/key", func(req *http.Request) {
		proven("", testMCPKey, body)(req)
		for _, m := range mutate {
			m(req)
		}
	})
	return rec.Code, bodyOf(rec.Body.Bytes())
}

func keyBody(key string) string { return `{"key":"` + key + `"}` }

func withStoredKey(a *appRig, scopes ...string) {
	a.keys.add(testAPIKey, MCPKey{
		ID: "key-1", UserID: "user-9", Scopes: scopes, Email: "k.com",
		AppMetadata: map[string]any{"role": "member"},
	})
}

func parseUnverified(t *testing.T, token string) jwt.MapClaims {
	t.Helper()
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestAKeyIsExchangedForAnAppResourceToken(t *testing.T) {
	a := newAppRig(t, appManifest())
	withStoredKey(a, "mcp:read")
	code, body := postKey(a, keyBody(testAPIKey))
	if code != http.StatusOK {
		t.Fatalf("status %d %v", code, body)
	}
	if body["expires_in"] != float64(300) {
		t.Errorf("expires_in %v, want 300", body["expires_in"])
	}
	token, _ := body["access_token"].(string)
	claims := jwt.MapClaims{}
	if _, err := jwt.NewParser().ParseWithClaims(token, claims, func(*jwt.Token) (any, error) { return []byte(testJWTSecret), nil }); err != nil {
		t.Fatalf("the token does not verify under the project secret: %v", err)
	}
	if aud, _ := claims.GetAudience(); len(aud) != 1 || aud[0] != appResource {
		t.Errorf("aud %v, want [%s]", aud, appResource)
	}
	if iss, _ := claims.GetIssuer(); iss != appIssuer {
		t.Errorf("iss %q, want %q", iss, appIssuer)
	}
	if claims["sub"] != "user-9" || claims["role"] != "authenticated" || claims["client_id"] != "api-key:key-1" || claims["scope"] != "mcp:read" {
		t.Errorf("claims: %v", claims)
	}
	if _, ok := claims["session_id"]; ok {
		t.Errorf("a key token carries a session_id: %v", claims)
	}
	if claims["email"] != "k.com" {
		t.Errorf("email: %v", claims["email"])
	}
	if meta, _ := claims["app_metadata"].(map[string]any); meta["role"] != "member" {
		t.Errorf("app_metadata: %v", claims["app_metadata"])
	}
	exp, _ := claims.GetExpirationTime()
	iat, _ := claims.GetIssuedAt()
	if exp == nil || iat == nil || exp.Sub(iat.Time) != 300*time.Second {
		t.Errorf("lifetime %v to %v, want 300s", iat, exp)
	}
}

// The key is looked up by the hash of the whole key, and the raw key is never stored or compared.
func TestTheKeyIsLookedUpByItsHash(t *testing.T) {
	a := newAppRig(t, appManifest())
	withStoredKey(a, "mcp:read")
	postKey(a, keyBody(testAPIKey))
	if len(a.keys.asked) != 1 || !bytes.Equal(a.keys.asked[0], hashMCPKey(testAPIKey)) || len(a.keys.asked[0]) != 32 {
		t.Errorf("looked up %x, want the SHA-256 of the key", a.keys.asked)
	}
	if len(a.keys.used) != 1 || a.keys.used[0] != "key-1" {
		t.Errorf("last_used_at recorded for %v, want key-1", a.keys.used)
	}
}

// The token a key is exchanged for works like the OAuth one: verify and data, with no session to check.
func TestAKeyTokenWorksOnVerifyAndData(t *testing.T) {
	a := newAppRig(t, appManifest())
	withStoredKey(a, "mcp:read")
	_, body := postKey(a, keyBody(testAPIKey))
	token, _ := body["access_token"].(string)
	code, verified := verify(t, a, token)
	if code != http.StatusOK || verified["client_id"] != "api-key:key-1" {
		t.Fatalf("verify: status %d %v", code, verified)
	}
	c := restCall{method: http.MethodGet, target: "/rest/v1/task?select=id"}
	if code, _, body := c.send(t, a, token); code != http.StatusOK {
		t.Fatalf("data: status %d %v", code, body)
	}
	// Its scope came from the key: a read-only key cannot write.
	w := restCall{method: http.MethodPost, target: "/rest/v1/task", body: `{"title":"x"}`}
	if code, _, _ := w.send(t, a, token); code != http.StatusForbidden {
		t.Errorf("write with a read-only key: status %d, want 403", code)
	}
	if a.sessions.called() != 0 {
		t.Errorf("a session was checked for a key token")
	}
}

func TestAKeyThatIsNotGoodIsRefused(t *testing.T) {
	revoked := time.Now().Add(-time.Hour)
	for name, set := range map[string]func(*appRig){
		"unknown": func(*appRig) {},
		"revoked": func(a *appRig) {
			a.keys.add(testAPIKey, MCPKey{ID: "key-1", UserID: "u", Scopes: []string{"mcp:read"}, RevokedAt: &revoked})
		},
	} {
		a := newAppRig(t, appManifest())
		set(a)
		code, body := postKey(a, keyBody(testAPIKey))
		if code != http.StatusUnauthorized || body["access_token"] != nil {
			t.Errorf("%s: status %d %v, want 401", name, code, body)
		}
		if len(a.keys.used) != 0 {
			t.Errorf("%s: a use was recorded", name)
		}
	}
}

// A body that is not a key never reaches the table.
func TestAMalformedKeyRequestIsRefusedBeforeTheTable(t *testing.T) {
	cases := map[string]struct {
		body   string
		status int
	}{
		"not JSON":       {`stmcp_x`, http.StatusBadRequest},
		"no key":         {`{}`, http.StatusBadRequest},
		"an empty key":   {`{"key":""}`, http.StatusBadRequest},
		"no prefix":      {keyBody(strings.TrimPrefix(testAPIKey, "stmcp_")), http.StatusUnauthorized},
		"another prefix": {keyBody("sk_" + testAPIKey), http.StatusUnauthorized},
		"too long":       {keyBody("stmcp_" + strings.Repeat("a", 5000)), http.StatusUnauthorized},
	}
	for name, c := range cases {
		a := newAppRig(t, appManifest())
		withStoredKey(a, "mcp:read")
		if code, _ := postKey(a, c.body); code != c.status {
			t.Errorf("%s: status %d, want %d", name, code, c.status)
		}
		if len(a.keys.asked) != 0 {
			t.Errorf("%s: the table was asked", name)
		}
	}
}

// Only the MCP may exchange a key: no proof, or a proof for another call, is refused and the table is not asked.
func TestAKeyIsExchangedOnlyForTheMCP(t *testing.T) {
	refusals := map[string]func(*http.Request){
		"no proof": func(req *http.Request) { req.Header.Del("X-Supatype-MCP-Proof") },
		"another project's key": func(req *http.Request) {
			proven("", "another-projects-key", keyBody(testAPIKey))(req)
		},
		"a proof for another route": func(req *http.Request) {
			req.URL.Path = "/app-mcp/auth/keys"
			proven("", testMCPKey, keyBody(testAPIKey))(req)
			req.URL.Path = "/app-mcp/auth/key"
		},
	}
	for name, mutate := range refusals {
		a := newAppRig(t, appManifest())
		withStoredKey(a, "mcp:read")
		code, body := postKey(a, keyBody(testAPIKey), mutate)
		if code != http.StatusUnauthorized || body["access_token"] != nil {
			t.Errorf("%s: status %d %v, want 401", name, code, body)
		}
		if len(a.keys.asked) != 0 {
			t.Errorf("%s: the table was asked", name)
		}
	}
}

func TestAKeyIsNotExchangedWhileTheAppMCPIsOff(t *testing.T) {
	off := appManifest()
	off.MCPApp.Enabled = false
	for name, m := range map[string]*proxy.RouteManifest{"disabled": off, "absent": {Schema: "public"}} {
		a := newAppRig(t, m)
		withStoredKey(a, "mcp:read")
		code, body := postKey(a, keyBody(testAPIKey))
		if code != http.StatusNotFound || body["error"] != "app_mcp_off" {
			t.Errorf("%s: status %d %v, want 404 app_mcp_off", name, code, body)
		}
		if len(a.keys.asked) != 0 {
			t.Errorf("%s: the table was asked", name)
		}
	}
}

// A key may carry only the scopes the app MCP knows, and a key with none is a read key.
func TestAKeyTokenCarriesOnlyKnownScopes(t *testing.T) {
	cases := map[string]struct {
		stored []string
		want   string
	}{
		"read and write":  {[]string{"mcp:read", "mcp:write"}, "mcp:read mcp:write"},
		"write only":      {[]string{"mcp:write"}, "mcp:write"},
		"unknown dropped": {[]string{"mcp:read", "admin"}, "mcp:read"},
		"none":            {nil, "mcp:read"},
	}
	for name, c := range cases {
		a := newAppRig(t, appManifest())
		withStoredKey(a, c.stored...)
		_, body := postKey(a, keyBody(testAPIKey))
		token, _ := body["access_token"].(string)
		if got := parseUnverified(t, token)["scope"]; got != c.want {
			t.Errorf("%s: scope %v, want %q", name, got, c.want)
		}
	}
}

// With no custom domain the audience is the platform origin; a custom domain's resource is named by
// the MCP, which is the one that knows which host the client used.
func TestAKeyTokenNamesTheResourceTheMCPAsksFor(t *testing.T) {
	a := newAppRigWith(t, appManifest(), WithAppMCPHosts([]string{"https://api.acme.com/mcp/v1"}))
	withStoredKey(a, "mcp:read")
	_, body := postKey(a, `{"key":"`+testAPIKey+`","resource":"https://api.acme.com/mcp/v1"}`)
	token, _ := body["access_token"].(string)
	if aud, _ := parseUnverified(t, token).GetAudience(); len(aud) != 1 || aud[0] != "https://api.acme.com/mcp/v1" {
		t.Errorf("aud %v", aud)
	}
	for name, resource := range map[string]string{
		"studio resource": appOrigin + "/mcp",
		"plain http":      "http://api.acme.com/mcp/v1",
		"another path":    "https://api.acme.com/rest/v1",
		"a query":         "https://api.acme.com/mcp/v1?x=1",
		"not a URL":       "acme",
	} {
		a := newAppRig(t, appManifest())
		withStoredKey(a, "mcp:read")
		if code, _ := postKey(a, `{"key":"`+testAPIKey+`","resource":"`+resource+`"}`); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, code)
		}
	}
}

// With no key table the exchange is refused rather than guessed at.
func TestAKeyIsRefusedWhereTheGatewayHasNoKeyTable(t *testing.T) {
	a := &appRig{sessions: &fakeSessions{}, keys: &fakeKeys{}}
	a.rig = newRigWith(t, "dev", appManifest(), []DepsOption{WithSessionCheck(a.sessions.check)}, withMCPKey)
	if code, _ := postKey(a, keyBody(testAPIKey)); code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", code)
	}
}
