package conf

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResourceScopesDecode(t *testing.T) {
	var p ResourceScopes
	require.NoError(t, p.Decode("https://mcp.example.com/mcp=mcp:read|mcp:write|org:*, https://b.example.com/mcp = mcp:read ,"))
	require.Equal(t, ResourceScopes{
		"https://mcp.example.com/mcp": {"mcp:read", "mcp:write", "org:*"},
		"https://b.example.com/mcp":   {"mcp:read"},
	}, p)

	var empty ResourceScopes
	require.NoError(t, empty.Decode(""))
	require.Empty(t, empty)
}

func TestResourceScopesDecodeRefusesBadFormats(t *testing.T) {
	for name, bad := range map[string]string{
		"no equals":           "https://x.example.com/mcp",
		"no resource":         "=mcp:read",
		"empty list":          "https://x.example.com/mcp=",
		"blank scope":         "https://x.example.com/mcp=mcp:read||mcp:write",
		"trailing bar":        "https://x.example.com/mcp=mcp:read|",
		"space in scope":      "https://x.example.com/mcp=mcp:read mcp:write",
		"repeated scope":      "https://x.example.com/mcp=mcp:read|mcp:read",
		"marker only":         "https://x.example.com/mcp=org:*",
		"concrete org scope":  "https://x.example.com/mcp=mcp:read|org:5f0d0e5e-6f4d-4a39-8f0c-2f3f1d6f7b11",
		"relative resource":   "/mcp=mcp:read",
		"resource query":      "https://x.example.com/mcp?a=b=mcp:read",
		"same resource twice": "https://x.example.com/mcp=mcp:read,https://X.example.com:443/mcp/=mcp:write",
	} {
		var p ResourceScopes
		require.Error(t, p.Decode(bad), name)
	}
}

func TestOAuthServerValidateResourceScopes(t *testing.T) {
	policy := ResourceScopes{"https://mcp.example.com/mcp": {"mcp:read", "org:*"}}

	cfg := OAuthServerConfiguration{ResourceScopes: policy}
	err := cfg.Validate()
	require.Error(t, err, "a policy with no allow-list would fail open")
	require.Contains(t, err.Error(), "ALLOWED_RESOURCES")

	cfg.AllowedResources = []string{"https://mcp.example.com/mcp"}
	require.NoError(t, cfg.Validate())

	cfg.AllowedResources = []string{"https://other.example.com/mcp"}
	err = cfg.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "https://mcp.example.com/mcp")
	require.Contains(t, err.Error(), "ALLOWED_RESOURCES")

	require.NoError(t, (&OAuthServerConfiguration{}).Validate(), "no policy, nothing to check")
}

func TestLoadGlobalReadsResourceScopesFromEnv(t *testing.T) {
	for k, v := range map[string]string{
		"SUPATYPE_SITE_URL":         "http://localhost:8080",
		"SUPATYPE_DB_DRIVER":        "postgres",
		"SUPATYPE_DB_DATABASE_URL":  "fake",
		"SUPATYPE_OPERATOR_TOKEN":   "token",
		"SUPATYPE_JWT_SECRET":       "secret",
		"SUPATYPE_API_EXTERNAL_URL": "http://localhost:9999",
	} {
		t.Setenv(k, v)
	}
	t.Setenv("SUPATYPE_OAUTH_SERVER_RESOURCE_SCOPES", "https://mcp.example.com/mcp=mcp:read|mcp:write|org:*")
	_, err := LoadGlobal("")
	require.ErrorContains(t, err, "ALLOWED_RESOURCES", "a policy with no allow-list fails open, so it fails at load")

	t.Setenv("SUPATYPE_OAUTH_SERVER_ALLOWED_RESOURCES", "https://mcp.example.com/mcp")
	gc, err := LoadGlobal("")
	require.NoError(t, err)
	require.Equal(t, ResourceScopes{"https://mcp.example.com/mcp": {"mcp:read", "mcp:write", "org:*"}}, gc.OAuthServer.ResourceScopes)

	t.Setenv("SUPATYPE_OAUTH_SERVER_ALLOWED_RESOURCES", "https://other.example.com/mcp")
	_, err = LoadGlobal("")
	require.ErrorContains(t, err, "ALLOWED_RESOURCES", "a policy for a resource that is not allowed fails at load")

	t.Setenv("SUPATYPE_OAUTH_SERVER_ALLOWED_RESOURCES", "")
	t.Setenv("SUPATYPE_OAUTH_SERVER_RESOURCE_SCOPES", "https://mcp.example.com/mcp=org:*")
	_, err = LoadGlobal("")
	require.Error(t, err, "a malformed policy fails at load")
}

func TestResourceScopesDecodeTakesMcpDeploy(t *testing.T) {
	var p ResourceScopes
	require.NoError(t, p.Decode("https://mcp.example.com/mcp=mcp:read|mcp:write|mcp:deploy|org:*"))
	require.Equal(t, ResourceScopes{"https://mcp.example.com/mcp": {"mcp:read", "mcp:write", "mcp:deploy", "org:*"}}, p)
}
