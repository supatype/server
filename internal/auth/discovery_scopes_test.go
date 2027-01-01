package auth

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
)

// The discovery document lists the MCP scopes this server's resources can be granted, and no other.
func TestDiscoveryListsTheMCPScopesThisServerCanGrant(t *testing.T) {
	const app, studio, platform = "https://abc.example.com/mcp/v1", "https://abc.example.com/mcp", "https://platform.example.com/mcp"
	policies := conf.ResourceScopes{platform: {"mcp:read", "mcp:write", "mcp:deploy", "org:*"}}
	for name, c := range map[string]struct {
		server conf.OAuthServerConfiguration
		want   string
	}{
		"any resource":        {conf.OAuthServerConfiguration{}, "mcp:read mcp:write"},
		"project":             {conf.OAuthServerConfiguration{AllowedResources: []string{studio, app}}, "mcp:read mcp:write"},
		"project without app": {conf.OAuthServerConfiguration{AllowedResources: []string{studio}}, ""},
		"platform": {conf.OAuthServerConfiguration{AllowedResources: []string{platform}, ResourceScopes: policies},
			"mcp:read mcp:write mcp:deploy"},
		"app narrowed by a policy": {conf.OAuthServerConfiguration{
			AllowedResources: []string{app}, ResourceScopes: conf.ResourceScopes{app: {"mcp:read"}},
		}, "mcp:read"},
	} {
		cfg := &conf.GlobalConfiguration{}
		cfg.JWT.Secret = "secret"
		cfg.OAuthServer = c.server
		got := []string{}
		for _, scope := range buildOpenIDConfiguration(cfg, "https://abc.example.com/auth/v1").ScopesSupported {
			if strings.HasPrefix(scope, "mcp:") {
				got = append(got, scope)
			}
		}
		require.Equal(t, c.want, strings.Join(got, " "), name)
	}
}
