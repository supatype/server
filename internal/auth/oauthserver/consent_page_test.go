package oauthserver

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
)

func consentRouter() http.Handler {
	r := chi.NewRouter()
	h := ConsentPageHandler(nil)
	r.Handle("/oauth/consent", h)
	r.Handle("/oauth/consent/*", h)
	return r
}

func getConsent(t *testing.T, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	consentRouter().ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestConsentPageServesIndexWithStrictCSP(t *testing.T) {
	rec := getConsent(t, http.MethodGet, "/oauth/consent?authorization_id=abc")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "text/html")
	require.Contains(t, rec.Body.String(), "<html")

	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "connect-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self'"} {
		require.Contains(t, csp, want)
	}
	require.Contains(t, csp, "img-src 'self' data:;")
	require.NotContains(t, csp, "https:")
	require.NotContains(t, csp, "unsafe-inline")
	require.NotContains(t, csp, "unsafe-eval")
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	require.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	require.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
	require.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"))
}

func TestConsentPageIndexUsesNoInlineCode(t *testing.T) {
	body := strings.ToLower(getConsent(t, http.MethodGet, "/oauth/consent").Body.String())
	require.NotContains(t, body, "<style")
	require.NotContains(t, body, " onclick")
	for _, tag := range strings.Split(body, "<script")[1:] {
		require.Contains(t, strings.SplitN(tag, ">", 2)[0], "src=", "no inline script under a strict CSP")
	}
}

func TestConsentPageRefusesOtherMethods(t *testing.T) {
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		require.Equal(t, http.StatusMethodNotAllowed, getConsent(t, m, "/oauth/consent").Code, m)
	}
	require.Equal(t, http.StatusOK, getConsent(t, http.MethodHead, "/oauth/consent").Code)
}

func TestConsentPageDoesNotServeTheReadmeOrEscape(t *testing.T) {
	require.Equal(t, http.StatusNotFound, getConsent(t, http.MethodGet, "/oauth/consent/README.md").Code)
	require.Equal(t, http.StatusNotFound, getConsent(t, http.MethodGet, "/oauth/consent/missing.js").Code)
	require.Equal(t, http.StatusNotFound, getConsent(t, http.MethodGet, "/oauth/consent/..%2f..%2fauthorize.go").Code)
	require.Equal(t, http.StatusNotFound, getConsent(t, http.MethodGet, "/oauth/consent/../consent_page.go").Code)
}

// The page is the built bundle, not the placeholder, and every file it names is one the server
// serves: a script or stylesheet it names that the embed lacks would be a blank page.
func TestConsentPageIsTheBuiltBundleAndServesEveryFileItNames(t *testing.T) {
	body := getConsent(t, http.MethodGet, "/oauth/consent").Body.String()
	require.Contains(t, body, `<div id="root">`, "the placeholder is still embedded; run the bundle script")
	require.NotContains(t, body, "supatype-env", "nothing serves /supatype-env.js for this page")

	const prefix = "/auth/v1/oauth/consent/"
	named := regexp.MustCompile(`(?:src|href)="(`+regexp.QuoteMeta(prefix)+`[^"]+)"`).FindAllStringSubmatch(body, -1)
	require.NotEmpty(t, named)
	for _, m := range named {
		rec := getConsent(t, http.MethodGet, "/oauth/consent/"+strings.TrimPrefix(m[1], prefix))
		require.Equal(t, http.StatusOK, rec.Code, m[1])
		require.NotEmpty(t, rec.Body.Bytes(), m[1])
	}
}

func consentCSP(t *testing.T, captcha *conf.CaptchaConfiguration) string {
	t.Helper()
	r := chi.NewRouter()
	h := ConsentPageHandler(func() *conf.CaptchaConfiguration { return captcha })
	r.Handle("/oauth/consent", h)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oauth/consent", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	return rec.Header().Get("Content-Security-Policy")
}

func TestConsentCSPStaysStrictWithoutCaptcha(t *testing.T) {
	for name, c := range map[string]*conf.CaptchaConfiguration{
		"nil":     nil,
		"off":     {Enabled: false, Provider: "turnstile", SiteKey: "k"},
		"no key":  {Enabled: true, Provider: "turnstile"},
		"unknown": {Enabled: true, Provider: "recaptcha", SiteKey: "k"},
	} {
		require.Equal(t, consentPageCSP, consentCSP(t, c), name)
	}
	require.NotContains(t, consentPageCSP, "frame-src")
}

func TestConsentCSPAllowsOnlyTurnstile(t *testing.T) {
	csp := consentCSP(t, &conf.CaptchaConfiguration{Enabled: true, Provider: "turnstile", SiteKey: "k"})
	require.Contains(t, csp, "script-src 'self' https://challenges.cloudflare.com;")
	require.Contains(t, csp, "frame-src https://challenges.cloudflare.com;")
	require.NotContains(t, csp, "hcaptcha")
	require.NotContains(t, csp, "unsafe-")
	require.Contains(t, csp, "default-src 'none'")
	require.Contains(t, csp, "frame-ancestors 'none'")
}

func TestConsentCSPAllowsOnlyHCaptcha(t *testing.T) {
	csp := consentCSP(t, &conf.CaptchaConfiguration{Enabled: true, Provider: "hcaptcha", SiteKey: "k"})
	require.Contains(t, csp, "script-src 'self' https://hcaptcha.com https://*.hcaptcha.com;")
	require.Contains(t, csp, "frame-src https://hcaptcha.com https://*.hcaptcha.com;")
	require.Contains(t, csp, "connect-src 'self' https://hcaptcha.com https://*.hcaptcha.com;")
	require.Contains(t, csp, "style-src 'self' https://hcaptcha.com https://*.hcaptcha.com;")
	require.NotContains(t, csp, "cloudflare")
	require.NotContains(t, csp, "unsafe-")
}
