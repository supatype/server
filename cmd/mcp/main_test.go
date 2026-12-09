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

// platformConfig is the platform deployment's whole configuration, set in the environment.
func platformConfig(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"SUPATYPE_MCP_TENANCY": "platform", "SUPATYPE_MCP_PLATFORM_RESOURCE": "https://mcp.example.test/mcp",
		"SUPATYPE_MCP_PLATFORM_ISSUER": "https://api.example.test/auth/v1", "SUPATYPE_MCP_CONTROL_PLANE_URL": "http://control-plane:4001",
		"SUPATYPE_MCP_PLATFORM_PROOF_KEY": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	} {
		t.Setenv(k, v)
	}
}

func TestPlatformTenancyMountsOnlyThePlatformMCP(t *testing.T) {
	platformConfig(t)
	svc, err := build()
	if err != nil {
		t.Fatal(err)
	}
	if svc.usage == nil {
		t.Error("the platform MCP counts its data calls, so it has a usage reporter")
	}
	h := svc.handler
	want := map[string]int{
		"/health": http.StatusOK, "/.well-known/oauth-protected-resource": http.StatusOK,
		"/.well-known/oauth-protected-resource/mcp": http.StatusOK,
		"/mcp":    http.StatusUnauthorized,
		"/mcp/v1": http.StatusNotFound,
		"/.well-known/oauth-protected-resource/mcp/v1": http.StatusNotFound,
	}
	for path, status := range want {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if path != "/mcp" && rec.Code == http.StatusMethodNotAllowed {
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		}
		if rec.Code != status {
			t.Errorf("%s status %d, want %d", path, rec.Code, status)
		}
	}
}
