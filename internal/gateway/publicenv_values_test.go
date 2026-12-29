package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/outerhealth"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/publicenv"
)

// publicValuesMux is the gateway answering from whichever manifest `current` holds.
func publicValuesMux(t *testing.T, current *atomic.Pointer[proxy.RouteManifest]) http.Handler {
	t.Helper()
	clearAmbientEnv(t)
	cfg := &config.Config{Mode: "standalone", AppMode: "none", AnonKey: publicEnvAnon, ServiceRoleKey: publicEnvService, JWTSecret: testJWTSecret}
	return buildOuterMux(
		cfg,
		func(*http.Request) *proxy.RouteManifest { return current.Load() },
		func() outerhealth.ProbeConfig { return outerhealth.ProbeConfigFrom(cfg, current.Load(), "") },
		http.NotFoundHandler(),
		nil,
		"publicenv-test",
		nil,
		nil,
		WithAPIExternalURL(publicEnvURL),
	)
}

// The values a project declares are served beside the address and anon key, and a change to the
// manifest reaches the next load with no restart.
func TestPublicEnvServesTheManifestsValues(t *testing.T) {
	var current atomic.Pointer[proxy.RouteManifest]
	current.Store(&proxy.RouteManifest{Schema: "public", PublicEnv: map[string]string{"STRIPE_PK": "pk_live_1"}})
	h := publicValuesMux(t, &current)

	doc := getPublicEnv(h, http.MethodGet, publicenv.JSONPath)
	want := `{"url":"` + publicEnvURL + `","anonKey":"` + publicEnvAnon + `","env":{"STRIPE_PK":"pk_live_1"}}`
	if doc.Code != http.StatusOK || doc.Body.String() != want {
		t.Fatalf("%s = %d %q, want %q", publicenv.JSONPath, doc.Code, doc.Body.String(), want)
	}
	js := getPublicEnv(h, http.MethodGet, publicenv.ScriptPath)
	if !strings.Contains(js.Body.String(), `"env":{"STRIPE_PK":"pk_live_1"}`) {
		t.Errorf("script = %q", js.Body.String())
	}

	current.Store(&proxy.RouteManifest{Schema: "public", PublicEnv: map[string]string{"STRIPE_PK": "pk_live_2"}})
	if got := getPublicEnv(h, http.MethodGet, publicenv.JSONPath).Body.String(); !strings.Contains(got, "pk_live_2") {
		t.Errorf("after a manifest change = %q, want the new value", got)
	}
}

// The app listener, which has no per-request manifest, is handed the live one, whatever the request.
func TestTheAppListenerServesThePublicValues(t *testing.T) {
	cfg := managedAppConfig()
	cfg.AnonKey = "anon-key-value"
	cfg.SupatypeURL = "https://p.example.test"
	manifest := &proxy.RouteManifest{Schema: "public", PublicEnv: map[string]string{"MAPS_KEY": "m1"}}
	h := NewAppHandler(&cfg, siteStub(), WithManifestFor(func(*http.Request) *proxy.RouteManifest { return manifest }))
	rec := appRequest(h, http.MethodGet, publicenv.JSONPath)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"env":{"MAPS_KEY":"m1"}`) {
		t.Errorf("%s: %d %q", publicenv.JSONPath, rec.Code, rec.Body.String())
	}
}

// A page on the project's custom domain is told to call that domain, on both listeners. Any other host
// gets the deployment's own address, whatever it claims to be.
func TestPublicEnvNamesTheCustomDomainAPageIsOn(t *testing.T) {
	const custom = "https://app.acme.test"
	cfg := managedAppConfig()
	cfg.AnonKey = publicEnvAnon
	hosts := WithAppMCPHosts([]string{publicEnvURL + "/mcp/v1", custom + "/mcp/v1"})
	manifest := WithManifestFor(func(*http.Request) *proxy.RouteManifest { return &proxy.RouteManifest{Schema: "public"} })
	app := NewAppHandler(&cfg, siteStub(), manifest, WithAPIExternalURL(publicEnvURL), hosts)
	api := buildPublicEnv(&Deps{Config: &cfg, APIExternalURL: publicEnvURL, MCPHosts: []string{custom + "/mcp/v1"}})
	for name, h := range map[string]http.Handler{"app listener": app, "api": api} {
		for host, want := range map[string]string{"app.acme.test": custom, "evil.test": publicEnvURL, "": publicEnvURL} {
			req := httptest.NewRequest(http.MethodGet, publicenv.ScriptPath, nil)
			req.Header.Set("X-Forwarded-Host", host)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if !strings.Contains(rec.Body.String(), `"url":"`+want+`"`) {
				t.Errorf("%s, page on %q: %q, want url %s", name, host, rec.Body.String(), want)
			}
		}
	}
}
