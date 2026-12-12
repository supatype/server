package oauthserver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/tokens"
	"github.com/supatype/server/internal/conf"
)

const (
	orgA = "5f0d0e5e-6f4d-4a39-8f0c-2f3f1d6f7b11"
	orgB = "0b1f5c1e-3a7e-4d6c-9a52-6d8a0a1f2c33"
)

func strPtr(s string) *string { return &s }

var (
	orgPolicy   = newScopePolicy([]string{"mcp:read", "mcp:write", "org:*"})
	plainPolicy = newScopePolicy([]string{"mcp:read", "mcp:write"})
)

func TestGrantedScopeNarrowsToReadOnly(t *testing.T) {
	got, err := orgPolicy.grantedScope("mcp:read mcp:write", strPtr("mcp:read org:"+orgA))
	require.NoError(t, err)
	require.Equal(t, "mcp:read org:"+orgA, got)
}

func TestGrantedScopeKeepsBothBaseScopesAndEveryOrg(t *testing.T) {
	got, err := orgPolicy.grantedScope("mcp:read mcp:write", strPtr("org:"+orgB+" mcp:write mcp:read org:"+orgA))
	require.NoError(t, err)
	require.Equal(t, "mcp:read mcp:write org:"+orgB+" org:"+orgA, got, "base scopes in the order asked, orgs in the order chosen")
}

func TestGrantedScopeCannotAddAScope(t *testing.T) {
	_, err := orgPolicy.grantedScope("mcp:read", strPtr("mcp:read mcp:write org:"+orgA))
	require.ErrorContains(t, err, "mcp:write")

	_, err = orgPolicy.grantedScope("mcp:read", strPtr("mcp:read email org:"+orgA))
	require.ErrorContains(t, err, "email")
}

func TestGrantedScopeNeedsABaseScope(t *testing.T) {
	_, err := orgPolicy.grantedScope("mcp:read mcp:write", strPtr("org:"+orgA))
	require.Error(t, err, "orgs alone grant nothing")
	_, err = orgPolicy.grantedScope("mcp:read mcp:write", strPtr(""))
	require.Error(t, err)
}

func TestGrantedScopeNeedsAnOrgWhenThePolicyTakesOrgs(t *testing.T) {
	_, err := orgPolicy.grantedScope("mcp:read", strPtr("mcp:read"))
	require.ErrorContains(t, err, "organisation")
}

func TestGrantedScopeRefusesAMalformedOrg(t *testing.T) {
	for _, bad := range []string{
		"org:", "org:*", "org:not-a-uuid", "org:" + strings.ReplaceAll(orgA, "-", ""),
		"org:{" + orgA + "}", "org:urn:uuid:" + orgA, "org:" + orgA + "x",
	} {
		_, err := orgPolicy.grantedScope("mcp:read", strPtr("mcp:read "+bad))
		require.Error(t, err, bad)
	}
}

func TestGrantedScopeDropsDuplicatesAndFoldsCase(t *testing.T) {
	got, err := orgPolicy.grantedScope("mcp:read mcp:write", strPtr("mcp:read mcp:read org:"+orgA+" org:"+strings.ToUpper(orgA)+" org:"+orgA))
	require.NoError(t, err)
	require.Equal(t, "mcp:read org:"+orgA, got)
}

func TestGrantedScopeRefusesAnOrgWhenThePolicyHasNone(t *testing.T) {
	_, err := plainPolicy.grantedScope("mcp:read", strPtr("mcp:read org:"+orgA))
	require.ErrorContains(t, err, "organisation")

	got, err := plainPolicy.grantedScope("mcp:read mcp:write", strPtr("mcp:read"))
	require.NoError(t, err, "narrowing still works without orgs")
	require.Equal(t, "mcp:read", got)
}

func TestGrantedScopeWithNoChoice(t *testing.T) {
	_, err := orgPolicy.grantedScope("mcp:read", nil)
	require.ErrorContains(t, err, "organisation", "there is no safe default for orgs")

	got, err := plainPolicy.grantedScope("mcp:read mcp:write", nil)
	require.NoError(t, err)
	require.Equal(t, "mcp:read mcp:write", got, "no orgs to choose, so what was asked is what is granted")
}

func TestGrantedScopeMustFitTheColumn(t *testing.T) {
	var scopes []string
	for i := 0; i < 60; i++ {
		scopes = append(scopes, "org:"+strings.Replace(orgA, "5f0d0e5e", padHex(i), 1))
	}
	_, err := orgPolicy.grantedScope("mcp:read", strPtr("mcp:read "+strings.Join(scopes, " ")))
	require.ErrorContains(t, err, "too many")

	got, err := orgPolicy.grantedScope("mcp:read", strPtr("mcp:read "+strings.Join(scopes[:40], " ")))
	require.NoError(t, err)
	require.LessOrEqual(t, len(got), maxGrantedScopeLength)
}

func padHex(i int) string {
	const digits = "0123456789abcdef"
	return "5f0d00" + string(digits[i/16]) + string(digits[i%16])
}

func TestGrantedScopeNeverCarriesTheMarker(t *testing.T) {
	_, err := orgPolicy.grantedScope("mcp:read", strPtr("mcp:read org:*"))
	require.Error(t, err)
}

func TestAutoApproveNeverForAPolicyResource(t *testing.T) {
	policies := conf.ResourceScopes{platformResource: {"mcp:read", "org:*"}}
	require.False(t, mayAutoApprove(policies, platformResource))
	require.True(t, mayAutoApprove(policies, "https://tasks.acme.com/mcp/v1"))
	require.True(t, mayAutoApprove(policies, ""))
	require.True(t, mayAutoApprove(nil, platformResource))
}

func TestConsentBodyDistinguishesAbsentFromEmpty(t *testing.T) {
	var absent, empty ConsentRequest
	require.NoError(t, decodeJSON(`{"action":"approve"}`, &absent))
	require.Nil(t, absent.Scope)
	require.NoError(t, decodeJSON(`{"action":"approve","scope":""}`, &empty))
	require.NotNil(t, empty.Scope)
	require.Equal(t, "", *empty.Scope)
}

func TestModelScopeListSplitsWhatWasGranted(t *testing.T) {
	got, err := orgPolicy.grantedScope("mcp:read", strPtr("mcp:read org:"+orgA))
	require.NoError(t, err)
	require.Equal(t, []string{"mcp:read", "org:" + orgA}, models.ParseScopeString(got))
}

func decodeJSON(raw string, into interface{}) error {
	return json.NewDecoder(strings.NewReader(raw)).Decode(into)
}

func policyServer() *Server {
	cfg := &conf.GlobalConfiguration{}
	cfg.OAuthServer.ResourceScopes = conf.ResourceScopes{platformResource: {"mcp:read", "mcp:write", "org:*"}}
	return &Server{config: cfg}
}

func authorizationFor(resource, scope string) *models.OAuthServerAuthorization {
	auth := &models.OAuthServerAuthorization{Scope: scope}
	if resource != "" {
		auth.Resource = &resource
	}
	return auth
}

func TestScopeToGrantUsesThePolicyOfTheAuthorizationsResource(t *testing.T) {
	s := policyServer()
	got, err := s.scopeToGrant(authorizationFor(platformResource, "mcp:read mcp:write"), strPtr("mcp:read org:"+orgA))
	require.NoError(t, err)
	require.Equal(t, "mcp:read org:"+orgA, got)

	_, err = s.scopeToGrant(authorizationFor(platformResource, "mcp:read mcp:write"), nil)
	require.Error(t, err, "an approve with no scope is refused when orgs are needed")
}

// A resource with no policy grants what was asked, as it always did, and refuses a scope choice
// rather than ignoring a narrowing the person believes they made.
func TestScopeToGrantWithoutPolicyIsUnchanged(t *testing.T) {
	s := policyServer()
	for _, resource := range []string{"", studioResource, appResource} {
		got, err := s.scopeToGrant(authorizationFor(resource, "mcp:read mcp:write"), nil)
		require.NoError(t, err, resource)
		require.Equal(t, "mcp:read mcp:write", got, resource)

		_, err = s.scopeToGrant(authorizationFor(resource, "mcp:read mcp:write"), strPtr("mcp:read"))
		require.Error(t, err, resource)
	}
}

func TestTokenResponseCarriesTheGrantedScopeOnlyForAPolicyResource(t *testing.T) {
	s := policyServer()
	granted := "mcp:read org:" + orgA

	withPolicy := map[string]interface{}{}
	s.addGrantedScope(withPolicy, &tokens.AccessTokenResponse{Scope: granted, Resource: platformResource})
	require.Equal(t, granted, withPolicy["scope"])

	for _, resource := range []string{"", appResource, studioResource} {
		without := map[string]interface{}{}
		s.addGrantedScope(without, &tokens.AccessTokenResponse{Scope: "mcp:read", Resource: resource})
		require.NotContains(t, without, "scope", resource)
	}
}

func TestGrantedScopeKeepsMcpDeployWhenTheChoiceKeepsIt(t *testing.T) {
	got, err := deployPolicy.grantedScope("mcp:read mcp:write mcp:deploy", strPtr("mcp:read mcp:write mcp:deploy org:"+orgA))
	require.NoError(t, err)
	require.Equal(t, "mcp:read mcp:write mcp:deploy org:"+orgA, got)
}

func TestGrantedScopeLetsThePersonNarrowMcpDeployAway(t *testing.T) {
	requested := "mcp:read mcp:write mcp:deploy"
	got, err := deployPolicy.grantedScope(requested, strPtr("mcp:read mcp:write org:"+orgA))
	require.NoError(t, err)
	require.Equal(t, "mcp:read mcp:write org:"+orgA, got, "records only")

	got, err = deployPolicy.grantedScope(requested, strPtr("mcp:read org:"+orgA))
	require.NoError(t, err)
	require.Equal(t, "mcp:read org:"+orgA, got, "read only")
}

func TestGrantedScopeCannotAddMcpDeployThatWasNotRequested(t *testing.T) {
	_, err := deployPolicy.grantedScope("mcp:read mcp:write", strPtr("mcp:read mcp:write mcp:deploy org:"+orgA))
	require.ErrorContains(t, err, "mcp:deploy")
}
