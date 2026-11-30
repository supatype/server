package oauthserver

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/supatype/server/internal/conf"
)

// consentUI is the default approval page: a static bundle built from <McpConsent /> in
// packages/react. Until that build lands the directory holds a placeholder (see its README).
//
//go:embed consentui
var consentUI embed.FS

// consentPageCSP is deliberately strict, and is what a project without captcha gets. The page runs only scripts and styles that ship in the
// bundle, talks only to its own origin and cannot be framed.
const consentPageCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"font-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

// ConsentPageHandler serves GET /oauth/consent and the bundle's files under /oauth/consent/*. It
// is mounted on both patterns of a chi router, because it reads the wildcard to find the file.
func ConsentPageHandler(captcha func() *conf.CaptchaConfiguration) http.Handler {
	bundle, err := fs.Sub(consentUI, "consentui")
	if err != nil {
		panic(err) // the directory is embedded at build time, so this is a build error
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := bundleFileName(chi.URLParam(r, "*"))
		if name == "" {
			http.NotFound(w, r)
			return
		}
		var cfg *conf.CaptchaConfiguration
		if captcha != nil {
			cfg = captcha()
		}
		setConsentPageHeaders(w.Header(), cfg)
		// #nosec G703 -- bundleFileName refuses .., backslashes and absolute paths, and bundle is the embedded, read-only consentui directory
		http.ServeFileFS(w, r, bundle, name)
	})
}

// bundleFileName maps the wildcard of the route to a file in the bundle. An empty wildcard is the
// page itself. It returns "" for anything that is not a plain file name inside the bundle, and for
// the README, which is for people reading the repository.
func bundleFileName(wildcard string) string {
	if wildcard == "" {
		return "index.html"
	}
	if strings.Contains(wildcard, "..") || strings.Contains(wildcard, "\\") || strings.HasPrefix(wildcard, "/") {
		return ""
	}
	clean := path.Clean(wildcard)
	if clean != wildcard || !fs.ValidPath(clean) || strings.EqualFold(path.Base(clean), "README.md") {
		return ""
	}
	return clean
}

func setConsentPageHeaders(h http.Header, captcha *conf.CaptchaConfiguration) {
	h.Set("Content-Security-Policy", consentPageCSPFor(captcha))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
}
