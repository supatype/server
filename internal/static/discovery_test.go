package static

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func discoverySite(t *testing.T) http.Handler {
	t.Helper()
	dir := t.TempDir()
	writeSiteFile(t, dir, "index.html", "app shell")
	writeSiteFile(t, dir, "404.html", "not found page")
	writeSiteFile(t, dir, ".well-known/oauth-client.json", `{"mine":true}`)
	writeSiteFile(t, dir, ".well-known/openid-configuration.html", "a page, not the file")
	if err := os.MkdirAll(filepath.Join(dir, ".well-known", "oauth-protected-resource"), 0o700); err != nil {
		t.Fatal(err)
	}
	return Handler(dir, true, CacheOpts{})
}

func writeSiteFile(t *testing.T, dir, name, body string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func getSite(h http.Handler, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// A client looking for sign-in metadata the site does not have is told so in JSON, never handed a page.
func TestUnknownSignInDiscoveryAddressIsAJSON404(t *testing.T) {
	t.Parallel()
	h := discoverySite(t)
	for _, path := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/",
		"/.well-known/oauth-protected-resource/mcp/v1",
		"/.well-known/oauth-authorization-server",
		"/.well-known/oauth-authorization-server/auth/v1",
		"/.well-known/openid-configuration",
		"/.well-known/openid-configuration/auth/v1",
	} {
		rec := getSite(h, path)
		if rec.Code != http.StatusNotFound || rec.Header().Get("Content-Type") != "application/json" ||
			rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("GET %s: %d %q %q", path, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
	}
}

func TestOtherWellKnownAddressesAreTheSites(t *testing.T) {
	t.Parallel()
	h := discoverySite(t)
	for path, want := range map[string]string{
		"/.well-known/oauth-client.json":               `{"mine":true}`,
		"/.well-known/apple-app-site-association":      "app shell",
		"/.well-known/openid-configuration-is-mine":    "app shell",
		"/docs/.well-known/oauth-authorization-server": "app shell",
	} {
		if rec := getSite(h, path); rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("GET %s: %d %q, want %q", path, rec.Code, rec.Body.String(), want)
		}
	}
}
