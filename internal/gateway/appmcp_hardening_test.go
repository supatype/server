package gateway

import (
	"net/http"
	"testing"
)

// A caller cannot present itself as the MCP: the markers it sends are gone before a hook or an
// upstream sees the request, on every route.
func TestTheMCPMarkersAreStrippedFromEveryOtherRequest(t *testing.T) {
	a := newAppRig(t, appManifest())
	token := sessionToken(t)
	for _, target := range []string{"/rest/v1/internal_things?select=*", "/rest/v1/task?select=id"} {
		a.do(http.MethodGet, target, func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set(viaHeader, viaMCP)
			req.Header.Set(mcpClientHeader, "forged-client")
		})
		got, ok := a.lastHit()
		if !ok {
			t.Fatalf("%s: nothing reached an upstream", target)
		}
		if got.header.Get(viaHeader) != "" || got.header.Get(mcpClientHeader) != "" {
			t.Errorf("%s: upstream saw via=%q client=%q", target, got.header.Get(viaHeader), got.header.Get(mcpClientHeader))
		}
	}
}

// An app call is the one thing that carries them, set by the gateway.
func TestAnAdmittedAppCallStillCarriesTheMarkers(t *testing.T) {
	a := newAppRig(t, appManifest())
	rec := a.do(http.MethodGet, "/rest/v1/task?select=id", func(req *http.Request) {
		proven(signApp(t, appClaims()), testMCPKey, "")(req)
		req.Header.Set(viaHeader, "forged")
	})
	got, ok := a.lastHit()
	if rec.Code != http.StatusOK || !ok || got.header.Get(viaHeader) != viaMCP || got.header.Get(mcpClientHeader) != "client-1" {
		t.Fatalf("status %d reached %v via=%q client=%q", rec.Code, ok, got.header.Get(viaHeader), got.header.Get(mcpClientHeader))
	}
}

// Only the end user's role can run an app call, whatever role the token claims.
func TestAnAppCallRunsOnlyAsTheAuthenticatedRole(t *testing.T) {
	for _, role := range []any{"service_role", "supabase_admin", "postgres", "anon", ""} {
		a := newAppRig(t, appManifest())
		rec := a.do(http.MethodGet, "/rest/v1/task?select=id", proven(signApp(t, appClaims(withClaim("role", role))), testMCPKey, ""))
		if rec.Code != http.StatusForbidden || bodyOf(rec.Body.Bytes())["error"] != "role_not_allowed" {
			t.Errorf("role %v: status %d %s, want 403 role_not_allowed", role, rec.Code, rec.Body.String())
		}
		if got, ok := a.lastHit(); ok {
			t.Errorf("role %v: reached %s", role, got.upstream)
		}
	}
}

func TestAKeyOfAUserWithAnotherRoleIsNotExchanged(t *testing.T) {
	a := newAppRig(t, appManifest())
	a.keys.add(testAPIKey, MCPKey{ID: "key-1", UserID: "user-9", Scopes: []string{"mcp:read"}, Role: "service_role"})
	if code, body := postKey(a, keyBody(testAPIKey)); code != http.StatusForbidden || body["error"] != "role_not_allowed" {
		t.Fatalf("status %d %v, want 403 role_not_allowed", code, body)
	}
}

// With no way to check a session, a token that carries one is refused rather than trusted.
func TestAnAppTokenIsRefusedWhenThereIsNoSessionCheck(t *testing.T) {
	a := &appRig{keys: &fakeKeys{}}
	a.rig = newRigWith(t, "dev", appManifest(), []DepsOption{WithAppMCP(a.keys, appIssuer)}, withMCPKey)
	rec := a.do(http.MethodGet, "/app-mcp/auth/verify", proven(signApp(t, appClaims()), testMCPKey, ""))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d %s, want 503", rec.Code, rec.Body.String())
	}
}
