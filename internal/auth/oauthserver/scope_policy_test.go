package oauthserver

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
)

const platformResource = "https://mcp.example.com/mcp"

var platformPolicies = conf.ResourceScopes{platformResource: {"mcp:read", "mcp:write", "org:*"}}

func requireInvalidScope(t *testing.T, err error) {
	t.Helper()
	var authzErr *authorizeError
	require.True(t, errors.As(err, &authzErr), "want an authorizeError, got %v", err)
	require.Equal(t, oAuth2ErrorInvalidScope, authzErr.code)
}

func TestScopePolicyForMatchesTheResourceWhateverItsSpelling(t *testing.T) {
	for _, resource := range []string{platformResource, platformResource + "/", "HTTPS://MCP.example.com:443/mcp"} {
		p, ok := scopePolicyFor(platformPolicies, resource)
		require.True(t, ok, resource)
		require.True(t, p.takesOrgs)
		require.Equal(t, []string{"mcp:read", "mcp:write"}, p.base)
	}
	for _, resource := range []string{"", "https://mcp.example.com/mcp/v1", "https://other.example.com/mcp"} {
		_, ok := scopePolicyFor(platformPolicies, resource)
		require.False(t, ok, resource)
	}
	_, ok := scopePolicyFor(nil, platformResource)
	require.False(t, ok)
}

func TestScopePolicyWithoutMarkerTakesNoOrgs(t *testing.T) {
	p := newScopePolicy([]string{"mcp:read"})
	require.False(t, p.takesOrgs)
	require.Equal(t, "mcp:read", p.defaultScope())
}

func TestScopePolicyDefaultIsEveryListedBaseScope(t *testing.T) {
	require.Equal(t, "mcp:read mcp:write", newScopePolicy([]string{"mcp:read", "mcp:write", "org:*"}).defaultScope())
}

func TestScopePolicyCheckRequested(t *testing.T) {
	p := newScopePolicy([]string{"mcp:read", "mcp:write", "org:*"})
	require.NoError(t, p.checkRequested("mcp:read"))
	require.NoError(t, p.checkRequested("mcp:write mcp:read"))

	for name, scope := range map[string]string{
		"unlisted":           "mcp:read email",
		"openid is unlisted": "openid",
		"org scope":          "mcp:read org:5f0d0e5e-6f4d-4a39-8f0c-2f3f1d6f7b11",
		"the marker":         "mcp:read org:*",
		"empty":              "",
	} {
		requireInvalidScope(t, p.checkRequested(scope))
		_ = name
	}
}

func TestResolveAuthorizeScopeWithPolicy(t *testing.T) {
	cfg := &conf.OAuthServerConfiguration{ResourceScopes: platformPolicies, DefaultScope: "email"}

	scope, err := resolveAuthorizeScope(cfg, "", platformResource)
	require.NoError(t, err)
	require.Equal(t, "mcp:read mcp:write", scope, "no scope asked: every listed base scope")

	scope, err = resolveAuthorizeScope(cfg, "mcp:read", platformResource)
	require.NoError(t, err)
	require.Equal(t, "mcp:read", scope)

	_, err = resolveAuthorizeScope(cfg, "email", platformResource)
	requireInvalidScope(t, err)
	_, err = resolveAuthorizeScope(cfg, "mcp:read org:5f0d0e5e-6f4d-4a39-8f0c-2f3f1d6f7b11", platformResource)
	requireInvalidScope(t, err)
}

// A resource with no policy is judged by effectiveScope and validateScopesForResource alone, which is
// the behaviour before policies existed.
func TestResolveAuthorizeScopeWithoutPolicyIsUnchanged(t *testing.T) {
	configs := map[string]*conf.OAuthServerConfiguration{
		"no policies":            {DefaultScope: "email"},
		"policy for another one": {DefaultScope: "email", ResourceScopes: conf.ResourceScopes{"https://elsewhere.example.com/mcp": {"mcp:read", "org:*"}}},
	}
	resources := []string{"", studioResource, appResource, appResource + "/", "https://tasks.acme.com/mcp/v1", platformResource}
	scopes := []string{"", "email", "openid profile", "mcp:read", "mcp:read mcp:write", "mcp:read email", "org:abc", "mcp:read org:abc"}

	for name, cfg := range configs {
		for _, resource := range resources {
			for _, requested := range scopes {
				want := effectiveScope(requested, resource, cfg.DefaultScope)
				wantErr := validateScopesForResource(want, resource)

				got, err := resolveAuthorizeScope(cfg, requested, resource)
				require.Equal(t, want, got, "%s %q %q", name, resource, requested)
				require.Equal(t, wantErr, err, "%s %q %q", name, resource, requested)
			}
		}
	}
}

func TestAuthorizeParamsUseThePolicy(t *testing.T) {
	cfg := &conf.GlobalConfiguration{}
	cfg.OAuthServer.ResourceScopes = platformPolicies
	cfg.OAuthServer.DefaultScope = "email"
	s := &Server{config: cfg}

	params := &AuthorizeParams{Resource: platformResource, CodeChallenge: pkceChallenge, CodeChallengeMethod: "S256"}
	require.NoError(t, s.validateRemainingAuthorizeParams(params))
	require.Equal(t, "mcp:read mcp:write", params.Scope)

	params = &AuthorizeParams{Resource: platformResource, Scope: "mcp:read org:x", CodeChallenge: pkceChallenge, CodeChallengeMethod: "S256"}
	requireInvalidScope(t, s.validateRemainingAuthorizeParams(params))
}

const deployResource = "https://mcp.example.com/deploy-mcp"

var (
	deployPolicies = conf.ResourceScopes{deployResource: {"mcp:read", "mcp:write", "mcp:deploy", "org:*"}}
	deployPolicy   = newScopePolicy([]string{"mcp:read", "mcp:write", "mcp:deploy", "org:*"})
)

// A resource whose policy lists mcp:deploy accepts it, asks for it by default, and a resource whose policy
// does not list it refuses it as it refuses any scope outside the policy.
func TestScopePolicyAcceptsMcpDeployOnlyWhenTheResourceListsIt(t *testing.T) {
	cfg := &conf.OAuthServerConfiguration{ResourceScopes: deployPolicies}
	scope, err := resolveAuthorizeScope(cfg, "", deployResource)
	require.NoError(t, err)
	require.Equal(t, "mcp:read mcp:write mcp:deploy", scope)

	scope, err = resolveAuthorizeScope(cfg, "mcp:read mcp:write mcp:deploy", deployResource)
	require.NoError(t, err)
	require.Equal(t, "mcp:read mcp:write mcp:deploy", scope)

	unlisted := &conf.OAuthServerConfiguration{ResourceScopes: platformPolicies}
	_, err = resolveAuthorizeScope(unlisted, "mcp:read mcp:write mcp:deploy", platformResource)
	requireInvalidScope(t, err)
	require.ErrorContains(t, deployPolicy.checkRequested("mcp:deploy org:"+orgA), "cannot be requested")
}

// mcp:deploy is not an app MCP scope: the app MCP resource still refuses it.
func TestTheAppMCPStillRefusesMcpDeploy(t *testing.T) {
	require.Error(t, validateScopesForResource("mcp:read mcp:deploy", appResource))
}
