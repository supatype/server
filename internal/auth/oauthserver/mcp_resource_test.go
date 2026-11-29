package oauthserver

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
)

const (
	studioResource = "https://api.example.com/mcp"
	appResource    = "https://api.example.com/mcp/v1"
)

func pagesServer() *Server {
	cfg := &conf.GlobalConfiguration{SiteURL: "https://app.example.com"}
	cfg.API.ExternalURL = "https://api.example.com"
	cfg.OAuthServer.AuthorizationPath = "https://api.example.com/studio/oauth/consent"
	cfg.OAuthServer.AuthorizationPages = conf.ResourcePages{
		appResource: "https://tasks.acme.com/oauth/consent",
	}
	return &Server{config: cfg}
}

func TestAuthorizationRedirectURLPicksPageByResource(t *testing.T) {
	s := pagesServer()
	require.Equal(t, "https://tasks.acme.com/oauth/consent?authorization_id=abc", s.authorizationRedirectURL("abc", appResource))
	require.Equal(t, "https://api.example.com/studio/oauth/consent?authorization_id=abc", s.authorizationRedirectURL("abc", studioResource), "unlisted resource falls back")
	require.Equal(t, "https://api.example.com/studio/oauth/consent?authorization_id=abc", s.authorizationRedirectURL("abc", ""), "no resource falls back")
}

func TestHasAuthorizationPage(t *testing.T) {
	s := pagesServer()
	require.True(t, s.hasAuthorizationPage(appResource))
	require.True(t, s.hasAuthorizationPage(studioResource), "fallback path is set")
	s.config.OAuthServer.AuthorizationPath = ""
	require.True(t, s.hasAuthorizationPage(appResource))
	require.False(t, s.hasAuthorizationPage(studioResource), "no page and no fallback")
}

func TestIsAuthorizationPageOriginAcceptsEachConfiguredPage(t *testing.T) {
	s := pagesServer()
	require.True(t, s.isAuthorizationPageOrigin("https://api.example.com"))
	require.True(t, s.isAuthorizationPageOrigin("https://tasks.acme.com"))
	require.False(t, s.isAuthorizationPageOrigin("http://tasks.acme.com"))
	require.False(t, s.isAuthorizationPageOrigin("https://evil.acme.com"))

	r := httptest.NewRequest(http.MethodPost, "/oauth/authorizations/x/consent", nil)
	r.Header.Set("Origin", "https://tasks.acme.com")
	require.NoError(t, s.validateRequestOrigin(r))
}

func TestValidateScopesForResource(t *testing.T) {
	require.NoError(t, validateScopesForResource("mcp:read", appResource))
	require.NoError(t, validateScopesForResource("mcp:read mcp:write", appResource))
	require.Error(t, validateScopesForResource("mcp:read email", appResource), "only mcp scopes on the app resource")
	require.Error(t, validateScopesForResource("mcp:admin", appResource))

	// The Studio resource and no resource are unchanged: mcp scopes stay unsupported there.
	require.NoError(t, validateScopesForResource("email profile", studioResource))
	require.Error(t, validateScopesForResource("mcp:read", studioResource))
	require.Error(t, validateScopesForResource("mcp:read", ""))
}

func TestEffectiveScope(t *testing.T) {
	require.Equal(t, "mcp:read", effectiveScope("", appResource, "email"), "no scope on the app resource means read")
	require.Equal(t, "mcp:write", effectiveScope("mcp:write", appResource, "email"))
	require.Equal(t, "email", effectiveScope("", studioResource, "email"), "Studio keeps the default scope")
	require.Equal(t, "email", effectiveScope("", "", "email"))
}

func TestIsAppMCPResource(t *testing.T) {
	require.True(t, isAppMCPResource(appResource))
	require.True(t, isAppMCPResource("https://api.example.com/mcp/v1/"))
	require.False(t, isAppMCPResource(studioResource))
	require.False(t, isAppMCPResource("https://api.example.com/mcp/v2"))
	require.False(t, isAppMCPResource(""))
}

func TestValidateRemainingAuthorizeParamsAppScopes(t *testing.T) {
	challenge := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	s := pagesServer()
	s.config.OAuthServer.DefaultScope = "email"

	params := &AuthorizeParams{Resource: appResource, CodeChallenge: challenge, CodeChallengeMethod: "S256"}
	require.NoError(t, s.validateRemainingAuthorizeParams(params))
	require.Equal(t, "mcp:read", params.Scope)

	params = &AuthorizeParams{Resource: appResource, Scope: "mcp:read mcp:write", CodeChallenge: challenge, CodeChallengeMethod: "S256"}
	require.NoError(t, s.validateRemainingAuthorizeParams(params))
	require.Equal(t, "mcp:read mcp:write", params.Scope)

	params = &AuthorizeParams{Resource: studioResource, CodeChallenge: challenge, CodeChallengeMethod: "S256"}
	require.NoError(t, s.validateRemainingAuthorizeParams(params))
	require.Equal(t, "email", params.Scope, "Studio behaviour unchanged")

	params = &AuthorizeParams{Resource: studioResource, Scope: "mcp:read", CodeChallenge: challenge, CodeChallengeMethod: "S256"}
	require.Error(t, s.validateRemainingAuthorizeParams(params), "mcp scopes are refused on the Studio resource")
}

func TestCheckDynamicRegistrationResource(t *testing.T) {
	listed := []string{appResource}
	require.NoError(t, checkDynamicRegistrationResource("", listed))
	require.NoError(t, checkDynamicRegistrationResource(studioResource, listed), "Studio is never listed")
	require.NoError(t, checkDynamicRegistrationResource(appResource, nil))
	err := checkDynamicRegistrationResource(appResource, []string{" " + appResource + " "})
	require.Error(t, err)
	require.Contains(t, err.Error(), "dynamic client registration is disabled for this resource")
}

func TestCheckClientMayUseResource(t *testing.T) {
	listed := []string{appResource}
	dynamic := &models.OAuthServerClient{RegistrationType: "dynamic"}
	manual := &models.OAuthServerClient{RegistrationType: "manual"}

	require.NoError(t, checkClientMayUseResource(manual, appResource, listed))
	require.NoError(t, checkClientMayUseResource(dynamic, studioResource, listed))
	require.NoError(t, checkClientMayUseResource(dynamic, appResource, nil))

	err := checkClientMayUseResource(dynamic, appResource, listed)
	var authzErr *authorizeError
	require.True(t, errors.As(err, &authzErr))
	require.Equal(t, "unauthorized_client", authzErr.code)
}

func TestClientVerified(t *testing.T) {
	require.True(t, clientVerified(&models.OAuthServerClient{RegistrationType: "manual"}))
	require.False(t, clientVerified(&models.OAuthServerClient{RegistrationType: "dynamic"}))
}

func TestAppResourceIsIssuedOnlyForTheProjectsOwnHosts(t *testing.T) {
	own := "https://api.example.com"
	evil := "https://evil.example/mcp/v1"
	require.Error(t, checkAppResourceHost(evil, nil, own), "empty list: only the own origin")
	require.NoError(t, checkAppResourceHost(appResource, nil, own))
	require.NoError(t, checkAppResourceHost("https://API.example.com:443/mcp/v1", nil, own), "normalised")
	require.NoError(t, checkAppResourceHost(studioResource, nil, own), "not an app resource")
	require.NoError(t, checkAppResourceHost("", nil, own))

	listed := []string{studioResource, "https://api.acme.com/mcp/v1"}
	require.NoError(t, checkAppResourceHost("https://api.acme.com/mcp/v1", listed, own), "a verified custom domain")
	require.Error(t, checkAppResourceHost(evil, listed, own))
	var ae *authorizeError
	require.ErrorAs(t, checkAppResourceHost(evil, listed, own), &ae)
	require.Equal(t, oAuth2ErrorInvalidTarget, ae.code)
}

func TestResourceListedNormalisesAndCoversEveryHostOfTheAppSurface(t *testing.T) {
	listed := []string{appResource, "https://api.acme.com/mcp/v1"}
	require.True(t, resourceListed("https://API.example.com:443/mcp/v1/", listed), "default port and case")
	require.True(t, resourceListed("https://api.acme.com/mcp/v1", []string{appResource}), "one app entry covers every host")
	require.True(t, resourceListed("https://unlisted.example/mcp/v1", listed))
	require.False(t, resourceListed(studioResource, listed))
	require.False(t, resourceListed("https://api.acme.com/mcp/v1", []string{studioResource}))
}

func TestAuthorizeRefusesAnAppResourceOnAnotherHost(t *testing.T) {
	challenge := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	s := pagesServer()
	params := &AuthorizeParams{Resource: "https://evil.example/mcp/v1", Scope: "mcp:read", CodeChallenge: challenge, CodeChallengeMethod: "S256"}
	var ae *authorizeError
	require.ErrorAs(t, s.validateRemainingAuthorizeParams(params), &ae)
	require.Equal(t, oAuth2ErrorInvalidTarget, ae.code)
}
