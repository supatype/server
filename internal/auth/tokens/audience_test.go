package tokens

import (
	"encoding/json"
	"testing"

	"github.com/gofrs/uuid"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/conf"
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

// With a resource policy configured, a session opened by an OAuth client must never be handed the
// user audience, which the gateway, auth API and PostgREST accept.
func TestRequireResourceAudience(t *testing.T) {
	client := uuid.Must(uuid.NewV4())
	policy := &conf.OAuthServerConfiguration{AllowedResources: []string{"https://mcp.example.com/mcp"}}
	scopesOnly := &conf.OAuthServerConfiguration{ResourceScopes: conf.ResourceScopes{"https://mcp.example.com/mcp": {"mcp:read"}}}
	none := &conf.OAuthServerConfiguration{}

	cases := []struct {
		name     string
		cfg      *conf.OAuthServerConfiguration
		client   *uuid.UUID
		resource *string
		wantErr  bool
	}{
		{"policy, client, no resource", policy, &client, nil, true},
		{"policy, client, empty resource", policy, &client, strPtr(""), true},
		{"policy, client, user audience", policy, &client, strPtr("authenticated"), true},
		{"scope policy, client, no resource", scopesOnly, &client, nil, true},
		{"policy, client, a resource", policy, &client, strPtr("https://mcp.example.com/mcp"), false},
		{"policy, not an OAuth client session", policy, nil, nil, false},
		{"policy, nil client id", policy, &uuid.Nil, nil, false},
		{"no policy, client, no resource", none, &client, nil, false},
		{"no policy, client, user audience", none, &client, strPtr("authenticated"), false},
	}
	for _, c := range cases {
		err := RequireResourceAudience(c.cfg, "authenticated", c.client, c.resource)
		require.Equal(t, c.wantErr, err != nil, c.name)
	}
}

func TestNamesResource(t *testing.T) {
	require.False(t, NamesResource("authenticated", nil))
	require.False(t, NamesResource("authenticated", strPtr("")))
	require.False(t, NamesResource("authenticated", strPtr("authenticated")))
	require.True(t, NamesResource("authenticated", strPtr("https://mcp.example.com/mcp")))
}
