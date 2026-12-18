package tokenaud

import (
	"github.com/supatype/server/internal/jwtsecret"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func unsignedToken(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("any"))
	require.NoError(t, err)
	return s
}

func TestWantDefaultsToAuthenticated(t *testing.T) {
	require.Equal(t, "authenticated", Want(""))
	require.Equal(t, "custom", Want("custom"))
}

func TestAccepts(t *testing.T) {
	cases := []struct {
		name string
		aud  []string
		want bool
	}{
		{"no audience, as on an API key", nil, true},
		{"empty audience from before D-41", []string{""}, true},
		{"the user audience", []string{"authenticated"}, true},
		{"the user audience among others", []string{"https://p.example/mcp", "authenticated"}, true},
		{"an MCP token", []string{"https://p.example/mcp"}, false},
		{"another audience", []string{"custom"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, Accepts(tc.aud, "authenticated"))
		})
	}
}

func TestForeign(t *testing.T) {
	require.True(t, Foreign(unsignedToken(t, jwt.MapClaims{"aud": "https://p.example/mcp"}), "authenticated"))
	require.True(t, Foreign(unsignedToken(t, jwt.MapClaims{"aud": 7}), "authenticated"), "a malformed aud is refused")
	require.False(t, Foreign(unsignedToken(t, jwt.MapClaims{"aud": "authenticated"}), "authenticated"))
	require.False(t, Foreign(unsignedToken(t, jwt.MapClaims{"role": "anon"}), "authenticated"))
	require.False(t, Foreign("not-a-jwt", "authenticated"))
	require.False(t, Foreign("", "authenticated"))
}

func TestSignedWith(t *testing.T) {
	project, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"aud": "x", "exp": 1}).SignedString([]byte("project-secret"))
	require.NoError(t, err)
	require.True(t, SignedWith(project, jwtsecret.Just("project-secret")), "an expired token is still the project's")
	require.False(t, SignedWith(project, jwtsecret.Just("another-secret")))
	require.False(t, SignedWith(project, jwtsecret.Just("")))
	require.False(t, SignedWith("not-a-jwt", jwtsecret.Just("project-secret")))
	none, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"aud": "x"}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	require.False(t, SignedWith(none, jwtsecret.Just("project-secret")))
}

func TestAcceptsClaimsReadsEveryAudienceShape(t *testing.T) {
	cases := []struct {
		name string
		aud  any
		want bool
	}{
		{"absent", nil, true},
		{"a string", "authenticated", true},
		{"a foreign string", "https://p.example/mcp", false},
		{"a string slice", []string{"https://p.example/mcp", "authenticated"}, true},
		{"a foreign string slice", []string{"https://p.example/mcp"}, false},
		{"a decoded JSON array", []any{"https://p.example/mcp", "authenticated"}, true},
		{"a decoded JSON array of foreign audiences", []any{"https://p.example/mcp"}, false},
		{"a JSON array with a non-string member", []any{"authenticated", 7}, false},
		{"a number", 7, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, AcceptsClaims(map[string]any{"aud": tc.aud}, "authenticated"))
		})
	}
}
