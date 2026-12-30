package gateway

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/static"
)

const creditMark = "data-supatype-credit"

func pageDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html><body>home</body></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The line follows the live manifest, so turning it on or off applies to the next request.
func TestTheAppListenerPutsTheLineOnWhenTheManifestSaysSo(t *testing.T) {
	cfg := managedAppConfig()
	on, off := true, false
	var live *proxy.RouteManifest
	h := NewAppHandler(&cfg, static.Handler(pageDir(t), false, static.CacheOpts{}),
		WithManifestFor(func(*http.Request) *proxy.RouteManifest { return live }))

	for name, tc := range map[string]struct {
		manifest *proxy.RouteManifest
		want     bool
	}{
		"no manifest yet": {nil, false},
		"nothing said":    {&proxy.RouteManifest{}, false},
		"on":              {&proxy.RouteManifest{SiteCredit: &on}, true},
		"off":             {&proxy.RouteManifest{SiteCredit: &off}, false},
	} {
		live = tc.manifest
		if got := strings.Contains(appRequest(h, http.MethodGet, "/").Body.String(), creditMark); got != tc.want {
			t.Errorf("%s: line = %v, want %v", name, got, tc.want)
		}
	}
}

func TestASelfHostedSiteNeverCarriesTheLine(t *testing.T) {
	on := true
	cfg := config.Config{Mode: "standalone", AppMode: "static", AppStaticDir: pageDir(t)}
	d := depsFor(t, &cfg, &proxy.RouteManifest{Schema: "public", SiteCredit: &on})
	rec := appRequest(buildApp(d), http.MethodGet, "/")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), creditMark) {
		t.Errorf("%d %q", rec.Code, rec.Body)
	}
}
