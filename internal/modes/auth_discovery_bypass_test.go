package modes

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// answerStatus runs one unsigned request through the tenant gate and returns the status.
func answerStatus(method, path string) int {
	h := TenantMiddlewareKeys(TenantKeys{LegacySecret: "shared"}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec.Code
}

// An MCP client looks for the sign-in server's metadata at the RFC 8414 path-insert address, with
// no tenant headers, so exactly those two GETs are admitted.
func TestAuthDiscoveryPathInsertDocumentsBypassTenantVerification(t *testing.T) {
	for _, path := range []string{
		"/.well-known/oauth-authorization-server/auth/v1",
		"/.well-known/openid-configuration/auth/v1",
	} {
		if got := answerStatus(http.MethodGet, path); got != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, got)
		}
	}
}

// The bypass opens nothing nearby: another path, another method or another document stays refused.
func TestAuthDiscoveryBypassIsNarrow(t *testing.T) {
	cases := []struct{ method, path string }{
		{http.MethodPost, "/.well-known/oauth-authorization-server/auth/v1"},
		{http.MethodPut, "/.well-known/openid-configuration/auth/v1"},
		{http.MethodGet, "/.well-known/oauth-authorization-server/other"},
		{http.MethodGet, "/.well-known/oauth-authorization-server/auth/v1/x"},
		{http.MethodGet, "/.well-known/oauth-authorization-server"},
		{http.MethodGet, "/.well-known/openid-configuration"},
		{http.MethodGet, "/.well-known/jwks.json/auth/v1"},
		{http.MethodGet, "/.well-known/oauth-protected-resource/auth/v1"},
		{http.MethodGet, "/rest/v1/users"},
	}
	for _, c := range cases {
		if got := answerStatus(c.method, c.path); got != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want 401", c.method, c.path, got)
		}
	}
}

// The router matches the raw path, so a request whose encoded form differs from the allowed path
// must not be admitted on the strength of its decoded form.
func TestAuthDiscoveryBypassRefusesEncodedVariants(t *testing.T) {
	for _, target := range []string{
		"/.well-known/oauth-authorization-server%2Fauth%2Fv1",
		"/.well-known/oauth-authorization-server/auth%2Fv1",
		"/.well-known/oauth-authorization-server/auth/v%31",
		"/.well-known/%6Fauth-authorization-server/auth/v1",
		"/.well-known/oauth-authorization-server/%2e/auth/v1",
		"/.well-known/oauth-authorization-server/auth/v1%2e",
	} {
		if got := answerStatus(http.MethodGet, target); got != http.StatusUnauthorized {
			t.Errorf("GET %s = %d, want 401", target, got)
		}
	}
}
