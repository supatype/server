package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"

	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/proxy"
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
		// A client may write the address with a trailing slash.
		"/.well-known/oauth-protected-resource/mcp/v1/": "app",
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

// The deployment's setting reaches the platform MCP: a deploy grant is shown the builder only with it on.
func TestPlatformTenancyShowsTheBuilderOnlyWhenTheDeploymentIncludesIt(t *testing.T) {
	for _, set := range []string{"", "true"} {
		platformConfig(t)
		t.Setenv("SUPATYPE_MCP_PLATFORM_BUILDER_ENABLED", set)
		svc, err := build()
		if err != nil {
			t.Fatal(err)
		}
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": "user-1", "aud": "https://mcp.example.test/mcp", "iss": "https://api.example.test/auth/v1",
			"scope": "mcp:read mcp:write mcp:deploy org:o1", "exp": time.Now().Add(time.Hour).Unix(),
		}).SignedString([]byte("a-key-the-mcp-does-not-hold-at-all"))
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		svc.handler.ServeHTTP(rec, req)
		listed := rec.Body.String()
		if !strings.Contains(listed, `"create_project"`) {
			t.Fatalf("builder %q: the deploy tools are not listed: %d %s", set, rec.Code, listed)
		}
		if got := strings.Contains(listed, `"start_build"`); got != (set == "true") {
			t.Errorf("builder %q: start_build listed = %v", set, got)
		}
	}
}

// A call may wait for its turn at the gateway before it starts, so the app MCP listens for that long more
// than the work may take, and a stopping replica waits for the longest such call.
func TestAppCallsAreGivenTheWaitOnTopOfTheWork(t *testing.T) {
	if got := waitingForATurn(mcpserver.HTTPUpstream{}).Timeout; got != 20*time.Second {
		t.Errorf("timeout = %v, want the 15s of the work and the 5s wait", got)
	}
	if got := waitingForATurn(mcpserver.HTTPUpstream{Timeout: time.Second}).Timeout; got != 6*time.Second {
		t.Errorf("timeout = %v, want a set timeout and the 5s wait", got)
	}
	if shutdownGrace != 25*time.Second {
		t.Errorf("shutdown grace = %v, want 25s", shutdownGrace)
	}
}

// The gateway keeps a call waiting only as long as it is told it may.
func TestTheGatewayIsToldOfTheWaitThisServiceAllowsFor(t *testing.T) {
	told := make(chan string, 1)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app-mcp/auth/verify":
			_, _ = w.Write([]byte(`{"sub":"u1","client_id":"c","scopes":["mcp:read"]}`))
		case "/app-mcp/models":
			_, _ = w.Write([]byte(`{"models":[{"model":"Task","schema":"public","table":"task","operations":["read"],"key":["id"],"fields":[{"name":"id","type":"uuid","readable":true}]}]}`))
		default:
			select {
			case told <- r.Header.Get(proxy.AppMCPLineWaitHeader):
			default:
			}
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer gateway.Close()
	callTaskList(t, gateway.URL)
	select {
	case got := <-told:
		if got != "5" {
			t.Errorf("%s = %q, want 5", proxy.AppMCPLineWaitHeader, got)
		}
	default:
		t.Fatal("no data call reached the gateway")
	}
}

// callTaskList lists the tasks of the project behind gateway through this service, as a signed-in user.
func callTaskList(t *testing.T, gateway string) {
	t.Helper()
	const origin = "https://ref.example.test"
	for k, v := range map[string]string{
		"SUPATYPE_MCP_TENANCY": "fixed", "SUPATYPE_MCP_PROJECT_REF": "ref", "SUPATYPE_MCP_PUBLIC_URL": origin,
		"SUPATYPE_MCP_GATEWAY_URL": gateway, "SUPATYPE_MCP_GATEWAY_KEY": strings.Repeat("k", 43),
	} {
		t.Setenv(k, v)
	}
	svc, err := build()
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "u1", "aud": origin + "/mcp/v1", "iss": origin + "/auth/v1", "client_id": "c",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
	}).SignedString([]byte(strings.Repeat("s", 32)))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, origin+"/mcp/v1", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task_list","arguments":{}}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	svc.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("answer %d %s", rec.Code, rec.Body)
	}
}
