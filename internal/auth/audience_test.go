package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
)

// A token issued for the project MCP names only the MCP resource, so the auth API refuses it:
// GET /auth/v1/user and every other authenticated route go through parseJWTClaims.
func TestParseJWTClaimsChecksTheAudience(t *testing.T) {
	api := API{config: &conf.GlobalConfiguration{JWT: conf.JWTConfiguration{Aud: "authenticated", Secret: "test-secret"}}}
	cases := []struct {
		desc   string
		claims jwt.MapClaims
		ok     bool
	}{
		{"a session token", jwt.MapClaims{"sub": "u", "aud": "authenticated"}, true},
		{"an API key has no audience", jwt.MapClaims{"role": "service_role"}, true},
		{"an MCP token", jwt.MapClaims{"sub": "u", "aud": "https://p.example/mcp"}, false},
		{"an MCP token listing another audience too", jwt.MapClaims{"sub": "u", "aud": []string{"https://p.example/mcp", "other"}}, false},
	}
	for _, c := range cases {
		t.Run(c.desc, func(t *testing.T) {
			signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c.claims).SignedString([]byte("test-secret"))
			require.NoError(t, err)
			_, err = api.parseJWTClaims(signed, httptest.NewRequest(http.MethodGet, "/user", nil))
			if c.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "audience")
		})
	}
}
