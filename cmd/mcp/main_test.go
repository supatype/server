package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func named(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(name)) })
}

func TestEachSurfaceGetsItsOwnPathsAndMetadata(t *testing.T) {
	h := combine(named("studio"), named("app"))
	want := map[string]string{
		"/mcp":                                  "studio",
		"/mcp/v1":                               "app",
		"/.well-known/oauth-protected-resource": "studio",
		"/.well-known/oauth-protected-resource/mcp":    "studio",
		"/.well-known/oauth-protected-resource/mcp/v1": "app",
		"/health": "studio",
	}
	for path, surface := range want {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Body.String() != surface {
			t.Errorf("%s is served by %q, want %q", path, rec.Body.String(), surface)
		}
	}
}

func TestBothSurfacesAnswerCORSTheSameWay(t *testing.T) {
	h := combine(named("studio"), named("app"))
	for _, path := range []string{"/mcp", "/mcp/v1", "/.well-known/oauth-protected-resource/mcp/v1"} {
		pre := httptest.NewRecorder()
		h.ServeHTTP(pre, httptest.NewRequest(http.MethodOptions, path, nil))
		if pre.Code != http.StatusNoContent || pre.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s preflight: status %d origin %q", path, pre.Code, pre.Header().Get("Access-Control-Allow-Origin"))
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Header().Get("Access-Control-Expose-Headers") == "" {
			t.Errorf("%s does not expose WWW-Authenticate", path)
		}
	}
}
