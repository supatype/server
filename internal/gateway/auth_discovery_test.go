package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/outerhealth"
	"github.com/supatype/server/internal/proxy"
)

// authDiscoveryMux builds the gateway with an auth handler that answers with the path it saw.
func authDiscoveryMux(t *testing.T) http.Handler {
	t.Helper()
	clearAmbientEnv(t)
	return authDiscoveryMuxFor(t, &config.Config{Mode: "standalone", AppMode: "none", JWTSecret: testJWTSecret})
}

// authDiscoveryMuxFor is authDiscoveryMux for the given configuration.
func authDiscoveryMuxFor(t *testing.T, cfg *config.Config) http.Handler {
	t.Helper()
	manifest := &proxy.RouteManifest{Schema: "public"}
	auth := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Auth-Saw", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	})
	return buildOuterMux(
		cfg,
		func(*http.Request) *proxy.RouteManifest { return manifest },
		func() outerhealth.ProbeConfig { return outerhealth.ProbeConfigFrom(cfg, manifest, "") },
		auth, nil, "auth-discovery-test", nil, nil,
	)
}

// RFC 8414 section 3.1 puts the well-known segment before the issuer's path, so the
// metadata for the issuer at /auth/v1 lives at the site root. Those two exact paths
// reach the sign-in server's own discovery handler rather than the app.
func TestAuthDiscoveryAtTheRFC8414Paths(t *testing.T) {
	h := authDiscoveryMux(t)
	for _, doc := range []string{"oauth-authorization-server", "openid-configuration"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/"+doc+"/auth/v1", nil))
		if got, want := rec.Header().Get("X-Auth-Saw"), "/.well-known/"+doc; rec.Code != http.StatusOK || got != want {
			t.Errorf("GET %s: status %d, auth saw %q, want 200 and %q", doc, rec.Code, got, want)
		}
	}
}

// Only the exact discovery paths are claimed. Anything else under /.well-known stays the app's.
func TestAuthDiscoveryClaimsNothingElse(t *testing.T) {
	h := authDiscoveryMux(t)
	for _, path := range []string{
		"/.well-known/oauth-authorization-server",
		"/.well-known/oauth-authorization-server/other",
		"/.well-known/security.txt",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if saw := rec.Header().Get("X-Auth-Saw"); saw != "" {
			t.Errorf("GET %s reached the auth handler as %q", path, saw)
		}
	}
}

// The platform server runs in managed mode with no Kong in front, so its tenant gate sees the
// well-known requests. The two RFC 8414 documents get through it, unsigned and as GET; nothing
// else under /.well-known does.
func TestAuthDiscoveryReachableInManagedMode(t *testing.T) {
	clearAmbientEnv(t)
	h := authDiscoveryMuxFor(t, &config.Config{
		Mode: "managed", AppMode: "none", JWTSecret: testJWTSecret, TenantHMACSecret: "shared",
	})
	for _, doc := range []string{"oauth-authorization-server", "openid-configuration"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/"+doc+"/auth/v1", nil))
		if got, want := rec.Header().Get("X-Auth-Saw"), "/.well-known/"+doc; rec.Code != http.StatusOK || got != want {
			t.Errorf("GET %s: status %d, auth saw %q, want 200 and %q", doc, rec.Code, got, want)
		}
	}
	refused := []struct{ method, path string }{
		{http.MethodPost, "/.well-known/oauth-authorization-server/auth/v1"},
		{http.MethodGet, "/.well-known/oauth-authorization-server/other"},
		{http.MethodGet, "/.well-known/oauth-authorization-server"},
	}
	for _, c := range refused {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("X-Auth-Saw") != "" {
			t.Errorf("%s %s: status %d, want 401 without reaching auth", c.method, c.path, rec.Code)
		}
	}
}
