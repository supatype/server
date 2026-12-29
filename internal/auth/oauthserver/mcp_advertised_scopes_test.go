package oauthserver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/mcp/appmcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

func advertisingProject() mcpserver.Project {
	return mcpserver.Project{
		Origin: "https://abc.supatype.io",
		Issuer: "https://abc.supatype.io/auth/v1",
	}
}

// A client that has no scope of its own asks for what the resource's metadata lists. Whatever the
// metadata lists must therefore pass the scope check the authorization server runs for that resource.
func TestStudioMCPAdvertisedScopesPassValidationForItsResource(t *testing.T) {
	p := advertisingProject()
	advertised := p.ProtectedResourceMetadata().ScopesSupported
	require.NotEmpty(t, advertised, "with no list a client falls back to the server-wide one, which names the app scopes")
	require.NoError(t, validateScopesForResource(strings.Join(advertised, " "), p.Resource()))
}

// Production failure: claude.ai asked the Studio MCP for mcp:read and mcp:write because they were
// the only scopes it had been told about, and the authorize request was refused.
func TestStudioMCPDoesNotAdvertiseTheAppScopes(t *testing.T) {
	advertised := advertisingProject().ProtectedResourceMetadata().ScopesSupported
	require.NotEmpty(t, advertised)
	for _, s := range advertised {
		require.False(t, models.IsMCPScope(s), "the Studio MCP resource refuses %s", s)
	}
}

func TestAppMCPAdvertisedScopesPassValidationForItsResource(t *testing.T) {
	p := advertisingProject()
	meta := appmcp.ProtectedResourceMetadata(p, "App", p.Issuer)
	require.NotEmpty(t, meta.ScopesSupported)
	require.NoError(t, validateScopesForResource(strings.Join(meta.ScopesSupported, " "), meta.Resource))
}
