package gateway

import (
	"net/http"
	"strings"
	"testing"
)

// studioResourceToken is a token for the Studio MCP resource of the same project.
func studioResourceToken(t *testing.T) string {
	return signApp(t, appClaims(withClaim("aud", []string{appOrigin + "/mcp"})))
}

// A token proven for one surface is refused on the other's routes, with a proof that is valid for the call.
func TestATokenProvenForOneMCPSurfaceIsRefusedOnTheOthersRoutes(t *testing.T) {
	appToken := signApp(t, appClaims())
	studioToken := studioResourceToken(t)
	cases := []struct{ name, token, target string }{
		{"studio token on app verify", studioToken, "/app-mcp/auth/verify"},
		{"studio token on app models", studioToken, "/app-mcp/models"},
		{"studio token on app data", studioToken, "/rest/v1/task"},
		{"app token on studio verify", appToken, "/studio/auth/verify"},
		{"app token on studio models", appToken, "/studio/models"},
		{"app token on the studio proxy", appToken, "/studio/proxy/rest/v1/task"},
	}
	for _, c := range cases {
		a := newAppRig(t, appManifest())
		assertAudienceRefused(t, a.rig, c.name, http.MethodGet, c.target, proven(c.token, testMCPKey, ""))
	}
}

// An app token reaches no route but the app MCP's own and the data API.
func TestAnAppTokenIsRefusedOutsideItsRoutes(t *testing.T) {
	token := signApp(t, appClaims())
	for _, target := range []string{
		"/auth/v1/user", "/storage/v1/object/b/k", "/functions/v1/echo", "/graphql/v1", "/studio/schema",
		"/admin/v1/users", "/studio/auth/verify",
	} {
		a := newAppRig(t, appManifest())
		assertAudienceRefused(t, a.rig, target, http.MethodGet, target, proven(token, testMCPKey, ""))
	}
}

// With no proof, or a proof that is not for this call, an app token is refused on its own routes too.
func TestAnAppTokenNeedsTheProofOnItsRoutes(t *testing.T) {
	token := signApp(t, appClaims())
	other := signApp(t, appClaims(withClaim("sub", "user-2")))
	for _, target := range []string{"/app-mcp/auth/verify", "/app-mcp/models", "/rest/v1/task?select=id"} {
		refusals := map[string]func(*http.Request){
			"no proof":              func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+token) },
			"another project's key": proven(token, "another-projects-key", ""),
			"a proof for another call": func(req *http.Request) {
				proven(token, testMCPKey, "")(req)
				req.URL.RawQuery = "x=1"
			},
			"a proof for another token": func(req *http.Request) {
				proven(other, testMCPKey, "")(req)
				req.Header.Set("Authorization", "Bearer "+token)
			},
		}
		for name, mutate := range refusals {
			a := newAppRig(t, appManifest())
			assertAudienceRefused(t, a.rig, name+" "+target, http.MethodGet, target, mutate)
		}
	}
}

// The app routes admit only a proven app-resource token. A token naming the user audience is not one.
func TestTheAppRoutesRefuseAUserAudienceToken(t *testing.T) {
	user := signApp(t, appClaims(withClaim("aud", "authenticated")))
	for _, target := range []string{"/app-mcp/auth/verify", "/app-mcp/models"} {
		a := newAppRig(t, appManifest())
		for name, mutate := range map[string]func(*http.Request){
			"bare":   func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+user) },
			"proven": proven(user, testMCPKey, ""),
		} {
			rec := a.do(http.MethodGet, target, mutate)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s: status %d %s, want 401", name, target, rec.Code, rec.Body.String())
			}
		}
	}
}

// A token naming both surfaces is ambiguous and is admitted on neither.
func TestATokenNamingBothMCPResourcesIsRefused(t *testing.T) {
	both := signApp(t, appClaims(withClaim("aud", []string{appResource, appOrigin + "/mcp"})))
	for _, target := range []string{"/app-mcp/auth/verify", "/studio/auth/verify", "/rest/v1/task"} {
		a := newAppRig(t, appManifest())
		assertAudienceRefused(t, a.rig, target, http.MethodGet, target, proven(both, testMCPKey, ""))
	}
}

// The Studio MCP keeps its routes: a Studio resource token with a proof is verified as before.
func TestTheStudioMCPStillWorksBesideTheAppMCP(t *testing.T) {
	a := newAppRig(t, appManifest())
	studio := signApp(t, appClaims(withClaim("aud", []string{appOrigin + "/mcp"}), withClaim("app_metadata", map[string]any{"role": "admin"})))
	rec := a.do(http.MethodGet, "/studio/auth/verify", asMCP(studio, testMCPKey))
	if rec.Code != http.StatusOK {
		t.Fatalf("studio verify: status %d %s", rec.Code, rec.Body.String())
	}
}

// The data API is where the audience guard stands for a signed-in user: their own token passes untouched.
func TestAUserTokenOnTheDataAPIIsUntouchedByTheAppMCP(t *testing.T) {
	a := newAppRig(t, appManifest())
	token := sessionToken(t)
	rec := a.do(http.MethodGet, "/rest/v1/internal_things?select=*", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
	})
	got, ok := a.lastHit()
	if rec.Code != http.StatusOK || !ok || got.upstream != "postgrest" {
		t.Fatalf("status %d (%s), reached %v", rec.Code, rec.Body.String(), ok)
	}
	if !strings.HasSuffix(got.header.Get("Authorization"), token) {
		t.Errorf("the user's own token was replaced")
	}
	if got.header.Get("X-Supatype-Via") != "" {
		t.Errorf("a user call is marked as MCP")
	}
}
