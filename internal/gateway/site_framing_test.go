package gateway

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
)

const cspHeader = "Content-Security-Policy"

// On Cloud the platform's Studio may always frame the site, and the project's own list comes from the
// live manifest, so a change applies to the next request and an origin taken off stops at once.
func TestTheAppListenerNamesWhoMayFrameTheSite(t *testing.T) {
	cfg := managedAppConfig()
	cfg.CorsPlatformOrigins = "https://studio.example.test"
	live := &proxy.RouteManifest{Schema: "public", FrameAncestors: []string{"https://partner.example.test"}}
	h := NewAppHandler(&cfg, siteStub(), WithAPIExternalURL("https://p.example.test/auth/v1"),
		WithManifestFor(func(*http.Request) *proxy.RouteManifest { return live }))

	const always = "frame-ancestors 'self' https://studio.example.test https://p.example.test"
	policy := func() string { return appRequest(h, http.MethodGet, "/about").Header().Get(cspHeader) }
	if got := policy(); got != always+" https://partner.example.test" {
		t.Errorf("policy = %q", got)
	}
	live = &proxy.RouteManifest{Schema: "public"}
	if got := policy(); got != always {
		t.Errorf("after the list was emptied: %q", got)
	}
	live = nil
	if got := policy(); got != always {
		t.Errorf("with no manifest yet: %q", got)
	}
	if got := appRequest(h, http.MethodGet, "/about").Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}
}

// A self-hosted server serves the site beside Studio, on the API's origin, and takes the project's list
// from the environment. Dev mode sends no policy: Studio and the app have ports of their own there.
func TestASelfHostedSiteNamesWhoMayFrameIt(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("home"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ mode, list, want string }{
		"nothing listed": {"standalone", "", "frame-ancestors 'self' https://api.example.test"},
		"a list":         {"standalone", "https://partner.example.test, bad entry,", "frame-ancestors 'self' https://api.example.test https://partner.example.test"},
		"any site":       {"standalone", "*", "frame-ancestors *"},
		"dev mode":       {"dev", "https://partner.example.test", ""},
	} {
		cfg := config.Config{Mode: tc.mode, AppMode: "static", AppStaticDir: dir, SiteFrameAncestors: tc.list}
		d := depsFor(t, &cfg, &proxy.RouteManifest{Schema: "public"})
		d.APIExternalURL = "https://api.example.test"
		rec := appRequest(buildApp(d), http.MethodGet, "/")
		if got := rec.Header().Get(cspHeader); rec.Code != http.StatusOK || got != tc.want {
			t.Errorf("%s: %d %q, want %q", name, rec.Code, got, tc.want)
		}
	}
}
