package tokens

import (
	"encoding/json"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func strPtr(s string) *string { return &s }

func TestAccessTokenAudience(t *testing.T) {
	cases := []struct {
		name     string
		userAud  string
		resource *string
		want     jwt.ClaimStrings
	}{
		{"no resource", "authenticated", nil, jwt.ClaimStrings{"authenticated"}},
		{"empty resource", "authenticated", strPtr(""), jwt.ClaimStrings{"authenticated"}},
		{"resource replaces the user audience", "authenticated", strPtr("https://mcp.example.com/mcp"), jwt.ClaimStrings{"https://mcp.example.com/mcp"}},
		{"custom user audience is dropped too", "custom", strPtr("https://mcp.example.com/mcp"), jwt.ClaimStrings{"https://mcp.example.com/mcp"}},
		{"resource equal to user audience is not duplicated", "authenticated", strPtr("authenticated"), jwt.ClaimStrings{"authenticated"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, AccessTokenAudience(tc.userAud, tc.resource))
		})
	}
}

func TestAccessTokenAudienceSerialisation(t *testing.T) {
	jwt.MarshalSingleStringAsArray = false

	single, err := json.Marshal(jwt.RegisteredClaims{Audience: AccessTokenAudience("authenticated", nil)})
	require.NoError(t, err)
	require.JSONEq(t, `{"aud":"authenticated"}`, string(single))

	bound, err := json.Marshal(jwt.RegisteredClaims{Audience: AccessTokenAudience("authenticated", strPtr("https://mcp.example.com/mcp"))})
	require.NoError(t, err)
	require.JSONEq(t, `{"aud":"https://mcp.example.com/mcp"}`, string(bound))
}
