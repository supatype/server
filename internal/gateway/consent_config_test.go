package gateway

import (
	"net/http"
	"testing"

	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/proxy"
)

// The consent page asks the gateway, not the auth service, for the app's name: the manifest is the
// gateway's, and the auth service never sees it.

func getConsentConfig(t *testing.T, a *appRig, host string) (int, map[string]any) {
	t.Helper()
	rec := a.do(http.MethodGet, "/auth/v1/oauth/consent/config", func(r *http.Request) {
		if host != "" {
			r.Host = host
		}
	})
	return rec.Code, bodyOf(rec.Body.Bytes())
}

func appName(body map[string]any) any {
	app, _ := body["app"].(map[string]any)
	return app["name"]
}

func TestConsentConfigNamesTheApp(t *testing.T) {
	a := newAppRig(t, appManifest())
	code, body := getConsentConfig(t, a, "tasks.example.com")
	if code != http.StatusOK {
		t.Fatalf("status %d %v", code, body)
	}
	if appName(body) != "Acme Tasks" {
		t.Errorf("name = %v, want Acme Tasks (body %v)", appName(body), body)
	}
	if hit, ok := a.lastHit(); ok && hit.upstream == "auth" {
		t.Errorf("the auth service answered %s; the gateway should", hit.path)
	}
}

func TestConsentConfigFallsBackToTheHost(t *testing.T) {
	unnamed := appManifest()
	unnamed.MCPApp.Name = "  "
	off := appManifest()
	off.MCPApp.Enabled = false
	absent := appManifest()
	absent.MCPApp = nil
	for name, m := range map[string]*proxy.RouteManifest{"blank": unnamed, "disabled": off, "absent": absent} {
		a := newAppRig(t, m)
		code, body := getConsentConfig(t, a, "tasks.example.com")
		if code != http.StatusOK || appName(body) != "tasks.example.com" {
			t.Errorf("%s: status %d name %v, want 200 tasks.example.com", name, code, appName(body))
		}
	}
}

func TestConsentConfigCarriesNothingElseAndIsNotCached(t *testing.T) {
	a := newAppRig(t, appManifest())
	rec := a.do(http.MethodGet, "/auth/v1/oauth/consent/config", nil)
	body := bodyOf(rec.Body.Bytes())
	if len(body) != 1 || body["app"] == nil {
		t.Errorf("body = %v, want only app", body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestConsentConfigTakesOnlyGET(t *testing.T) {
	a := newAppRig(t, appManifest())
	rec := a.do(http.MethodPost, "/auth/v1/oauth/consent/config", nil)
	if bodyOf(rec.Body.Bytes())["app"] != nil {
		t.Errorf("POST was answered with the configuration: %d %s", rec.Code, rec.Body.String())
	}
}

func consentCaptchaBody(t *testing.T, c *conf.CaptchaConfiguration) map[string]any {
	t.Helper()
	a := newAppRigWith(t, appManifest(), WithConsentCaptcha(func() *conf.CaptchaConfiguration { return c }))
	_, body := getConsentConfig(t, a, "tasks.example.com")
	return body
}

func TestConsentConfigCarriesTheCaptchaWidgetWhenOn(t *testing.T) {
	body := consentCaptchaBody(t, &conf.CaptchaConfiguration{
		Enabled: true, Provider: "turnstile", Secret: "shh", SiteKey: "0x4AAA",
	})
	captcha, _ := body["captcha"].(map[string]any)
	if captcha["provider"] != "turnstile" || captcha["site_key"] != "0x4AAA" || len(captcha) != 2 {
		t.Errorf("captcha = %v, want provider and site_key only", body["captcha"])
	}
}

func TestConsentConfigOmitsCaptchaWhenOffOrKeyless(t *testing.T) {
	for name, c := range map[string]*conf.CaptchaConfiguration{
		"nil":     nil,
		"off":     {Enabled: false, Provider: "turnstile", SiteKey: "k"},
		"keyless": {Enabled: true, Provider: "turnstile", Secret: "s"},
	} {
		if _, has := consentCaptchaBody(t, c)["captcha"]; has {
			t.Errorf("%s: captcha present", name)
		}
	}
}
