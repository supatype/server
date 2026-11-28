package studioauth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
)

func audienceRequest(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/studio/auth/verify", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func memberConfig() Config {
	return Config{
		JWTSecret: testSecret, AdminRoles: DefaultAdminRoles,
		StudioRole: func(string) (string, bool) { return "admin", true },
	}
}

func tokenWithAud(aud any) string {
	return signClaims(jwt.MapClaims{"sub": "user-1", "role": "authenticated", "aud": aud, "exp": time.Now().Add(time.Hour).Unix()})
}

// Studio access refuses an MCP token unless the gateway checked an MCP proof for that very token
// (gateway/audience_guard.go). The guard is the gate; this is the second lock behind it.
func TestResolveAccessRefusesAForeignAudience(t *testing.T) {
	mcp := tokenWithAud("https://p.example/mcp")
	res := ResolveAccess(audienceRequest(mcp), memberConfig())
	if res.Allowed || refusalStatus(res) != http.StatusUnauthorized {
		t.Fatalf("MCP token without a proof: allowed=%v status=%d", res.Allowed, refusalStatus(res))
	}

	proven := audienceRequest(mcp)
	proven = proven.WithContext(mcpproof.WithVerified(proven.Context(), mcp))
	if res := ResolveAccess(proven, memberConfig()); !res.Allowed {
		t.Fatalf("MCP token with a checked proof: %q", res.Message)
	}

	other := audienceRequest(mcp)
	other = other.WithContext(mcpproof.WithVerified(other.Context(), "a-different-token"))
	if res := ResolveAccess(other, memberConfig()); res.Allowed {
		t.Fatal("a proof checked for another token admitted this one")
	}
}

func TestResolveAccessAdmitsTheUserAudience(t *testing.T) {
	for name, token := range map[string]string{
		"string":        tokenWithAud("authenticated"),
		"list":          tokenWithAud([]string{"authenticated"}),
		"none":          signClaims(jwt.MapClaims{"sub": "user-1", "role": "authenticated"}),
		"configured":    tokenWithAud("custom"),
		"other ignored": tokenWithAud([]string{"https://p.example/mcp", "authenticated"}),
	} {
		cfg := memberConfig()
		if name == "configured" {
			cfg.JWTAud = "custom"
		}
		if res := ResolveAccess(audienceRequest(token), cfg); !res.Allowed {
			t.Errorf("%s: refused: %q", name, res.Message)
		}
	}
}

// The token the gateway mints to act as Studio names the user audience, whatever the caller's said,
// so PostgREST (jwt-aud) accepts it. A session's claims pass through unchanged.
func TestClaimsForUpstreamNameTheUserAudience(t *testing.T) {
	mcp := jwt.MapClaims{"sub": "u", "aud": []any{"https://p.example/mcp"}}
	got := claimsForUpstream(mcp, "")
	if got["aud"] != "authenticated" {
		t.Fatalf("aud %v, want authenticated", got["aud"])
	}
	if aud, _ := mcp.GetAudience(); len(aud) != 1 || aud[0] != "https://p.example/mcp" {
		t.Fatal("the caller's own claims were changed")
	}
	session := jwt.MapClaims{"sub": "u", "aud": "authenticated"}
	if got := claimsForUpstream(session, ""); got["aud"] != "authenticated" {
		t.Fatalf("session aud %v", got["aud"])
	}
}
