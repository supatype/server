package static

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func siteWith(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// nosniff makes a browser refuse a script or stylesheet with the wrong type, so what a build ships
// must be sent with its real one, compressed or not.
func TestBuildFilesAreSentWithATypeNosniffAccepts(t *testing.T) {
	want := map[string]string{
		"app.js":           "javascript",
		"app.mjs":          "javascript",
		"app.css":          "text/css",
		"app.wasm":         "application/wasm",
		"data.json":        "application/json",
		"site.webmanifest": "application/manifest+json",
		"logo.svg":         "image/svg+xml",
		"app.js.map":       "application/json",
		"index.html":       "text/html",
	}
	files := map[string]string{}
	for name := range want {
		files["assets/"+name] = "x"
	}
	h := SecurityHeaders(Handler(siteWith(t, files), false, CacheOpts{}), nil)
	for name, ctype := range want {
		for _, encoding := range []string{"", "gzip"} {
			path := "/assets/" + name
			if name == "index.html" {
				path = "/assets/"
			}
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Accept-Encoding", encoding)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if got := rec.Header().Get("Content-Type"); rec.Code != http.StatusOK || !strings.Contains(got, ctype) {
				t.Errorf("%s (%q): %d %q, want %s", name, encoding, rec.Code, got, ctype)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("%s: X-Content-Type-Options = %q", name, got)
			}
		}
	}
}

func TestEveryKindOfAnswerNamesWhoMayFrameIt(t *testing.T) {
	dir := siteWith(t, map[string]string{"index.html": "home", "about.html": "about", "404.html": "gone", "assets/app.js": "x"})
	list := []string{"https://studio.example.test"}
	h := SecurityHeaders(Handler(dir, true, CacheOpts{}), func() []string { return list })
	const want = "frame-ancestors 'self' https://studio.example.test"
	for name, path := range map[string]string{
		"the root": "/", "a pretty URL": "/about", "the SPA fallback": "/some/route", "the 404 page": "/assets/none.js", "a service miss": "/rest/v1/x",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if got := rec.Header().Get("Content-Security-Policy"); got != want {
			t.Errorf("%s: policy = %q, want %q", name, got, want)
		}
		if got := rec.Header().Get("X-Frame-Options"); got != "" {
			t.Errorf("%s: X-Frame-Options = %q, want none", name, got)
		}
	}

	// A page the browser already holds takes the new list from the 304 that revalidates it.
	first := httptest.NewRecorder()
	h.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/", nil))
	list = nil
	again := httptest.NewRequest(http.MethodGet, "/", nil)
	again.Header.Set("If-Modified-Since", first.Header().Get("Last-Modified"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, again)
	if got := rec.Header().Get("Content-Security-Policy"); rec.Code != http.StatusNotModified || got != "frame-ancestors 'self'" {
		t.Errorf("revalidated: %d %q", rec.Code, got)
	}
}

func TestFramePolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		origins []string
		want    string
	}{
		"none":                           {nil, "frame-ancestors 'self'"},
		"origins, each once":             {[]string{"https://a.test", "http://localhost:3000", "https://a.test"}, "frame-ancestors 'self' https://a.test http://localhost:3000"},
		"anyone":                         {[]string{"https://a.test", "*"}, "frame-ancestors *"},
		"another directive":              {[]string{"https://a.test; script-src *"}, "frame-ancestors 'self'"},
		"another directive, in the host": {[]string{"https://a;script-src"}, "frame-ancestors 'self'"},
		"a scheme alone, a path, a line": {[]string{"https:", "https://a.test/x", "https://a.test\nX: y", "", "'none'"}, "frame-ancestors 'self'"},
	} {
		if got := framePolicy(tc.origins); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
