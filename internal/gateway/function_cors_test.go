package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
)

const (
	fnProjectOrigin = "https://project.example"
	fnWidgetOrigin  = "https://widget.example"
	fnEvilOrigin    = "https://evil.example"
)

// corsWorker stands in for a functions worker whose handler sets CORS headers of its own.
func corsWorker(t *testing.T, seen *[]string) rigOption {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		*seen = append(*seen, req.Method+" "+req.URL.EscapedPath())
		w.Header().Set("Access-Control-Allow-Origin", "https://own.example")
		w.Header().Set("Access-Control-Allow-Methods", "PURGE")
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Vary", "X-Own")
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	return func(cfg *config.Config) { cfg.FunctionsWorkerURL = srv.URL }
}

func corsRig(t *testing.T, mode string, functionCORS map[string]string) (*rig, *[]string) {
	t.Helper()
	m := &proxy.RouteManifest{
		Schema:             "public",
		Services:           proxy.SwitchesOf(map[string]bool{proxy.ServiceFunctions: true}),
		CorsAllowedOrigins: []string{fnProjectOrigin},
		FunctionCORS:       proxy.FunctionCORSMap{},
	}
	for name, value := range functionCORS {
		m.FunctionCORS[name] = json.RawMessage(value)
	}
	seen := &[]string{}
	return newRigWith(t, mode, m, nil, corsWorker(t, seen)), seen
}

func (r *rig) browser(t *testing.T, method, target, origin string) *httptest.ResponseRecorder {
	return r.do(method, target, func(req *http.Request) {
		withTenant(req)
		req.Header.Set("apikey", signedAPIKey(t, "anon"))
		req.Header.Set("Origin", origin)
		if method == http.MethodOptions {
			req.Header.Set("Access-Control-Request-Method", "POST")
		}
	})
}

func expectPreflight(t *testing.T, r *rig, target, origin string, status int) {
	t.Helper()
	rec := r.browser(t, http.MethodOptions, target, origin)
	want := []string{origin}
	if status != http.StatusNoContent {
		want = nil
	}
	if rec.Code != status || !slices.Equal(rec.Header().Values("Access-Control-Allow-Origin"), want) {
		t.Errorf("preflight %s from %s = %d %v, want %d %v", target, origin,
			rec.Code, rec.Header().Values("Access-Control-Allow-Origin"), status, want)
	}
}

func TestAFunctionsOriginsReplaceTheProjectListOnItsPathOnly(t *testing.T) {
	for _, mode := range []string{"standalone", "managed"} {
		t.Run(mode, func(t *testing.T) {
			r, seen := corsRig(t, mode, map[string]string{"widget": `{"origins":["https://Widget.example/"]}`})
			for _, target := range []string{"/functions/v1/widget", "/functions/v1/widget/deeper?x=1"} {
				expectPreflight(t, r, target, fnWidgetOrigin, http.StatusNoContent)
				expectPreflight(t, r, target, fnProjectOrigin, http.StatusForbidden)
			}
			for _, target := range []string{"/functions/v1/other", "/functions/v1/widget2"} {
				expectPreflight(t, r, target, fnProjectOrigin, http.StatusNoContent)
				expectPreflight(t, r, target, fnWidgetOrigin, http.StatusForbidden)
			}
			if len(*seen) != 0 {
				t.Errorf("preflights reached the worker: %v", *seen)
			}
		})
	}
}

func TestAFunctionsOriginsSendOneSetOfHeadersAndVary(t *testing.T) {
	r, _ := corsRig(t, "standalone", map[string]string{"widget": `{"origins":["https://widget.example"]}`})

	allowed := r.browser(t, http.MethodPost, "/functions/v1/widget", fnWidgetOrigin).Header()
	if got := allowed.Values("Access-Control-Allow-Origin"); !slices.Equal(got, []string{fnWidgetOrigin}) {
		t.Errorf("allow-origin = %v, want only %s", got, fnWidgetOrigin)
	}
	if got := allowed.Values("Access-Control-Allow-Methods"); len(got) != 0 {
		t.Errorf("the worker's allow-methods got through: %v", got)
	}
	if !slices.Contains(allowed.Values("Vary"), "Origin") {
		t.Errorf("vary = %v, want Origin", allowed.Values("Vary"))
	}

	for _, method := range []string{http.MethodPost, http.MethodOptions} {
		refused := r.browser(t, method, "/functions/v1/widget", fnProjectOrigin).Header()
		if got := refused.Values("Access-Control-Allow-Origin"); len(got) != 0 {
			t.Errorf("%s: a refused origin was allowed: %v", method, got)
		}
		if !slices.Contains(refused.Values("Vary"), "Origin") {
			t.Errorf("%s: vary = %v, want Origin on a refusal", method, refused.Values("Vary"))
		}
	}
}

func TestAnEmptyOriginsListAllowsNoBrowserOrigin(t *testing.T) {
	r, _ := corsRig(t, "standalone", map[string]string{"widget": `{"origins":[]}`})
	expectPreflight(t, r, "/functions/v1/widget", fnProjectOrigin, http.StatusForbidden)
}

func TestSelfPassesThePreflightAndTheResponseThroughUntouched(t *testing.T) {
	for _, mode := range []string{"dev", "standalone", "managed"} {
		t.Run(mode, func(t *testing.T) {
			r, seen := corsRig(t, mode, map[string]string{"hook": `"self"`})
			for _, method := range []string{http.MethodOptions, http.MethodPost} {
				rec := r.browser(t, method, "/functions/v1/hook", fnEvilOrigin)
				h := rec.Header()
				if rec.Code != http.StatusTeapot {
					t.Fatalf("%s status = %d, want the function's 418", method, rec.Code)
				}
				for name, want := range map[string]string{
					"Access-Control-Allow-Origin":      "https://own.example",
					"Access-Control-Allow-Methods":     "PURGE",
					"Access-Control-Allow-Credentials": "true",
					"Vary":                             "X-Own",
				} {
					if got := h.Values(name); !slices.Equal(got, []string{want}) {
						t.Errorf("%s %s = %v, want [%s]", method, name, got, want)
					}
				}
			}
			if want := []string{"OPTIONS /hook", "POST /hook"}; !slices.Equal(*seen, want) {
				t.Errorf("worker saw %v, want %v", *seen, want)
			}
		})
	}
}

// Every one of these is, or could be read as, something other than a plain call to the function that
// has the override. None may take it.
func TestAPathTrickCannotPickUpAnotherFunctionsOverride(t *testing.T) {
	r, seen := corsRig(t, "standalone", map[string]string{"hook": `"self"`, "functions": `"self"`, "hooks": `"self"`})
	for _, target := range []string{
		"/functions/v1/hook%2F..%2Fother",
		"/functions/v1/other%2F..%2Fhook",
		"/functions/v1/hook%2fdeeper",
		"/functions/v1/%68ook",
		"/functions/v1/other/../hook",
		"/functions/v1/hook/../other",
		"/functions/v1/hook/%2e%2e/other",
		"/functions/v1/functions/v1/other",
		"/functions/v1/hooks/moderate",
		"/functions/v1/Hook",
		"/functions%2Fv1/hook",
		"/rest/v1/hook",
	} {
		rec := r.browser(t, http.MethodOptions, target, fnEvilOrigin)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s status = %d, want the project's 403", target, rec.Code)
		}
	}
	if len(*seen) != 0 {
		t.Errorf("the worker was reached: %v", *seen)
	}
}

func TestAMalformedSettingFollowsTheProjectList(t *testing.T) {
	for _, value := range []string{
		`"all"`, `"SELF"`, `{}`, `null`, `7`, `["*"]`,
		`{"origins":"*"}`, `{"origins":null}`, `{"origins":[7]}`,
		`{"origins":["*"],"extra":true}`,
		`{"origins":["*","https://a.example/path"]}`,
		`{"origins":["ftp://a.example"]}`,
	} {
		t.Run(value, func(t *testing.T) {
			r, seen := corsRig(t, "standalone", map[string]string{"widget": value})
			expectPreflight(t, r, "/functions/v1/widget", fnEvilOrigin, http.StatusForbidden)
			expectPreflight(t, r, "/functions/v1/widget", fnProjectOrigin, http.StatusNoContent)
			if len(*seen) != 0 {
				t.Errorf("the worker was reached: %v", *seen)
			}
		})
	}
}

func TestAManifestWithoutFunctionCORSKeepsTheProjectList(t *testing.T) {
	r, _ := corsRig(t, "standalone", nil)
	expectPreflight(t, r, "/functions/v1/widget", fnProjectOrigin, http.StatusNoContent)
	expectPreflight(t, r, "/functions/v1/widget", fnEvilOrigin, http.StatusForbidden)
}

// A tenant whose configuration cannot be read has no manifest. Its functions follow the project's
// layer, never a wider one.
func TestARequestWithNoManifestFollowsTheProjectLayer(t *testing.T) {
	project := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	}
	noManifest := func(*http.Request) *proxy.RouteManifest { return nil }
	rec := httptest.NewRecorder()
	withFunctionCORS(noManifest, project)(http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/functions/v1/widget", nil))
	if rec.Code != http.StatusTeapot {
		t.Errorf("status = %d, want the project layer's answer", rec.Code)
	}
}
