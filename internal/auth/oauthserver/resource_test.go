package oauthserver

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/conf"
)

func TestCheckResourceAllowed(t *testing.T) {
	const mcp = "https://mcp.example.com/mcp"

	require.NoError(t, checkResourceAllowed(mcp, nil), "empty list allows any resource")
	require.NoError(t, checkResourceAllowed("", []string{mcp}), "no resource is never refused")
	require.NoError(t, checkResourceAllowed(mcp, []string{"https://other.example.com", " " + mcp + " "}))

	err := checkResourceAllowed("https://evil.example.com", []string{mcp})
	require.Error(t, err)
	var authzErr *authorizeError
	require.True(t, errors.As(err, &authzErr))
	require.Equal(t, "invalid_target", authzErr.code)

	require.Error(t, checkResourceAllowed(mcp+"/", []string{mcp}), "match is exact")
}

func TestCheckResourcePKCE(t *testing.T) {
	const mcp = "https://mcp.example.com/mcp"

	require.NoError(t, checkResourcePKCE(mcp, "S256"))
	require.NoError(t, checkResourcePKCE(mcp, "s256"))
	require.NoError(t, checkResourcePKCE("", "plain"), "plain stays accepted without a resource")

	err := checkResourcePKCE(mcp, "plain")
	require.Error(t, err)
	var authzErr *authorizeError
	require.True(t, errors.As(err, &authzErr))
	require.Equal(t, "invalid_request", authzErr.code)
	require.Error(t, checkResourcePKCE(mcp, ""))
}

// On an instance with a resource policy, an OAuth client is never issued the user audience, so a
// request with no resource, or with the user audience as its resource, is refused.
func TestCheckResourceRequired(t *testing.T) {
	const mcp = "https://mcp.example.com/mcp"
	allowed := &conf.OAuthServerConfiguration{AllowedResources: []string{mcp}}
	scopes := &conf.OAuthServerConfiguration{ResourceScopes: conf.ResourceScopes{mcp: {"mcp:read"}}}
	none := &conf.OAuthServerConfiguration{}

	for name, cfg := range map[string]*conf.OAuthServerConfiguration{"allow-list": allowed, "scope policy": scopes} {
		for _, resource := range []string{"", "authenticated"} {
			err := checkResourceRequired(resource, "authenticated", cfg)
			require.Error(t, err, "%s, resource %q", name, resource)
			var authzErr *authorizeError
			require.True(t, errors.As(err, &authzErr))
			require.Equal(t, "invalid_target", authzErr.code)
		}
		require.NoError(t, checkResourceRequired(mcp, "authenticated", cfg))
	}
	require.NoError(t, checkResourceRequired("", "authenticated", none), "no policy keeps today's behaviour")
	require.NoError(t, checkResourceRequired("authenticated", "authenticated", none))
}

// checkResource runs the required, user-audience and allow-list steps in that order, so the
// first reason a request fails is the one reported.
func TestCheckResourceRunsEveryStepInOrder(t *testing.T) {
	const mcp = "https://mcp.example.com/mcp"
	cfg := &conf.OAuthServerConfiguration{AllowedResources: []string{mcp}}

	require.NoError(t, checkResource(mcp, "authenticated", cfg))
	for resource, want := range map[string]string{
		"":                         "resource is required: this server issues tokens only for an allowed resource",
		"authenticated":            `resource "authenticated" is not allowed`,
		"https://evil.example.com": `resource "https://evil.example.com" is not allowed`,
	} {
		err := checkResource(resource, "authenticated", cfg)
		var authzErr *authorizeError
		require.True(t, errors.As(err, &authzErr), "resource %q", resource)
		require.Equal(t, "invalid_target", authzErr.code)
		require.Equal(t, want, authzErr.message)
	}
	require.NoError(t, checkResource("", "authenticated", &conf.OAuthServerConfiguration{}), "no policy keeps today's behaviour")
}
