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
		{"resource adds second audience", "authenticated", strPtr("https://mcp.example.com/mcp"), jwt.ClaimStrings{"authenticated", "https://mcp.example.com/mcp"}},
		{"user audience stays first", "custom", strPtr("https://mcp.example.com/mcp"), jwt.ClaimStrings{"custom", "https://mcp.example.com/mcp"}},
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

	both, err := json.Marshal(jwt.RegisteredClaims{Audience: AccessTokenAudience("authenticated", strPtr("https://mcp.example.com/mcp"))})
	require.NoError(t, err)
	require.JSONEq(t, `{"aud":["authenticated","https://mcp.example.com/mcp"]}`, string(both))

	var back jwt.RegisteredClaims
	require.NoError(t, json.Unmarshal(both, &back))
	aud, err := back.GetAudience()
	require.NoError(t, err)
	require.Equal(t, "authenticated", aud[0])
}
