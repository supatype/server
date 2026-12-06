package oauthserver

// These flow tests need the database, like every OAuthClientTestSuite test, and run in CI. They take a
// policy resource from a pending authorization through consent, the code exchange and a refresh.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/shared"
	"github.com/supatype/server/internal/conf"
)

// distinctOrgScopes is n different org: scopes. Repeats of one id collapse to a single scope, so only
// distinct ids can push a grant past the length the consent column holds.
func distinctOrgScopes(n int) string {
	scopes := make([]string, n)
	for i := range scopes {
		scopes[i] = fmt.Sprintf("org:00000000-0000-4000-8000-%012d", i)
	}
	return strings.Join(scopes, " ")
}

const flowVerifier = "a-code-verifier-that-is-long-enough-to-be-used-for-pkce-0123456789"

// useScopePolicy puts platformResource under the policy mcp:read|mcp:write|org:* for one test.
func (ts *OAuthClientTestSuite) useScopePolicy() {
	previous := ts.Config.OAuthServer.ResourceScopes
	ts.Config.OAuthServer.ResourceScopes = conf.ResourceScopes{platformResource: {"mcp:read", "mcp:write", "org:*"}}
	ts.T().Cleanup(func() { ts.Config.OAuthServer.ResourceScopes = previous })
}

// pendingFlowAuthorization stores a pending authorization for user and resource, asking for scope.
func (ts *OAuthClientTestSuite) pendingFlowAuthorization(user *models.User, client *models.OAuthServerClient, resource, scope string) *models.OAuthServerAuthorization {
	sum := sha256.Sum256([]byte(flowVerifier))
	authz := models.NewOAuthServerAuthorization(models.NewOAuthServerAuthorizationParams{
		ClientID:            client.ID,
		RedirectURI:         "https://example.com/callback",
		Scope:               scope,
		State:               "state",
		Resource:            resource,
		CodeChallenge:       base64.RawURLEncoding.EncodeToString(sum[:]),
		CodeChallengeMethod: "S256",
		TTL:                 10 * time.Minute,
	})
	require.NoError(ts.T(), models.CreateOAuthServerAuthorization(ts.DB, authz))
	if user != nil {
		require.NoError(ts.T(), authz.SetUser(ts.DB, user.ID))
	}
	return authz
}

// consent posts a consent decision for authz as user. A nil scope sends no scope field.
func (ts *OAuthClientTestSuite) consent(user *models.User, authz *models.OAuthServerAuthorization, action string, scope *string) (*httptest.ResponseRecorder, error) {
	body := map[string]interface{}{"action": action}
	if scope != nil {
		body["scope"] = *scope
	}
	raw, err := json.Marshal(body)
	require.NoError(ts.T(), err)

	r := httptest.NewRequest(http.MethodPost, "/oauth/authorizations/"+authz.AuthorizationID+"/consent", bytes.NewReader(raw))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("authorization_id", authz.AuthorizationID)
	ctx := context.WithValue(r.Context(), chi.RouteCtxKey, rctx)
	r = r.WithContext(shared.WithUser(ctx, user))

	w := httptest.NewRecorder()
	return w, ts.Server.OAuthServerConsent(w, r)
}

func (ts *OAuthClientTestSuite) refresh(client *models.OAuthServerClient, refreshToken string) map[string]interface{} {
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", nil)
	r = r.WithContext(shared.WithOAuthServerClient(r.Context(), client))
	w := httptest.NewRecorder()
	err := ts.Server.handleRefreshTokenGrant(r.Context(), w, r, &OAuthTokenParams{GrantType: "refresh_token", RefreshToken: refreshToken})
	require.NoError(ts.T(), err)
	return decodeTokenResponse(ts, w)
}

func decodeTokenResponse(ts *OAuthClientTestSuite, w *httptest.ResponseRecorder) map[string]interface{} {
	var out map[string]interface{}
	require.NoError(ts.T(), json.Unmarshal(w.Body.Bytes(), &out))
	return out
}

func (ts *OAuthClientTestSuite) accessTokenScope(resp map[string]interface{}) string {
	claims := &v0hooks.AccessTokenClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(resp["access_token"].(string), claims)
	require.NoError(ts.T(), err)
	return claims.Scope
}

func codeOf(ts *OAuthClientTestSuite, resp *httptest.ResponseRecorder) string {
	var out ConsentResponse
	require.NoError(ts.T(), json.Unmarshal(resp.Body.Bytes(), &out))
	u, err := url.Parse(out.RedirectURL)
	require.NoError(ts.T(), err)
	return u.Query().Get("code")
}

func (ts *OAuthClientTestSuite) TestConsentGrantedScopeReachesTokenClaimResponseAndRefresh() {
	ts.useScopePolicy()
	user := ts.createTestUser("flow@example.com")
	client, _ := ts.createTestOAuthClient()
	authz := ts.pendingFlowAuthorization(user, client, platformResource, "mcp:read mcp:write")

	granted := "mcp:read org:" + orgA
	w, err := ts.consent(user, authz, "approve", &granted)
	require.NoError(ts.T(), err)

	stored, err := models.FindActiveOAuthServerConsentByUserAndClient(ts.DB, user.ID, client.ID)
	require.NoError(ts.T(), err)
	require.Equal(ts.T(), granted, stored.Scopes, "the stored consent carries the granted scope")

	resp := ts.exchangeFor(client, codeOf(ts, w), platformResource)
	require.Equal(ts.T(), granted, resp["scope"], "RFC 6749 5.1: the token response says what was granted")
	require.Equal(ts.T(), granted, ts.accessTokenScope(resp), "the access token scope claim")

	refreshed := ts.refresh(client, resp["refresh_token"].(string))
	require.Equal(ts.T(), granted, refreshed["scope"])
	require.Equal(ts.T(), granted, ts.accessTokenScope(refreshed), "a refresh keeps the granted scope")
}

func (ts *OAuthClientTestSuite) TestConsentRefusals() {
	ts.useScopePolicy()
	user := ts.createTestUser("refuse@example.com")
	client, _ := ts.createTestOAuthClient()

	cases := map[string]*string{
		"no scope field":         nil,
		"adds a scope":           strPtr("mcp:read email org:" + orgA),
		"no organisation":        strPtr("mcp:read"),
		"malformed organisation": strPtr("mcp:read org:nope"),
		"no base scope":          strPtr("org:" + orgA),
		"too long":               strPtr("mcp:read " + distinctOrgScopes(60)),
	}
	for name, scope := range cases {
		authz := ts.pendingFlowAuthorization(user, client, platformResource, "mcp:read mcp:write")
		_, err := ts.consent(user, authz, "approve", scope)
		require.Error(ts.T(), err, name)

		after, ferr := models.FindOAuthServerAuthorizationByID(ts.DB, authz.AuthorizationID)
		require.NoError(ts.T(), ferr)
		require.Equal(ts.T(), models.OAuthServerAuthorizationPending, after.Status, "%s: nothing was approved", name)
		require.Equal(ts.T(), "mcp:read mcp:write", after.Scope, "%s: the scope was not rewritten", name)
	}
}

func (ts *OAuthClientTestSuite) TestPolicyResourceNeverAutoApproves() {
	ts.useScopePolicy()
	user := ts.createTestUser("repeat@example.com")
	client, _ := ts.createTestOAuthClient()
	ts.createTestConsent(user.ID.String(), client.ID.String(), []string{"mcp:read", "mcp:write", "org:" + orgA})

	authz := ts.pendingFlowAuthorization(nil, client, platformResource, "mcp:read")
	r := httptest.NewRequest(http.MethodGet, "/oauth/authorizations/"+authz.AuthorizationID, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("authorization_id", authz.AuthorizationID)
	r = r.WithContext(shared.WithUser(context.WithValue(r.Context(), chi.RouteCtxKey, rctx), user))
	w := httptest.NewRecorder()
	require.NoError(ts.T(), ts.Server.OAuthServerGetAuthorization(w, r))

	var details AuthorizationDetailsResponse
	require.NoError(ts.T(), json.Unmarshal(w.Body.Bytes(), &details), "consent details, not a redirect")
	require.Equal(ts.T(), authz.AuthorizationID, details.AuthorizationID)

	after, err := models.FindOAuthServerAuthorizationByID(ts.DB, authz.AuthorizationID)
	require.NoError(ts.T(), err)
	require.Equal(ts.T(), models.OAuthServerAuthorizationPending, after.Status)
}

// A resource with no policy still auto-approves a repeat authorize, and a consent with no scope
// grants what was asked: the behaviour before policies.
func (ts *OAuthClientTestSuite) TestResourceWithoutPolicyIsUnchanged() {
	ts.useScopePolicy()
	user := ts.createTestUser("plain@example.com")
	client, _ := ts.createTestOAuthClient()
	ts.createTestConsent(user.ID.String(), client.ID.String(), []string{"mcp:read"})

	authz := ts.pendingFlowAuthorization(nil, client, appResource, "mcp:read")
	r := httptest.NewRequest(http.MethodGet, "/oauth/authorizations/"+authz.AuthorizationID, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("authorization_id", authz.AuthorizationID)
	r = r.WithContext(shared.WithUser(context.WithValue(r.Context(), chi.RouteCtxKey, rctx), user))
	require.NoError(ts.T(), ts.Server.OAuthServerGetAuthorization(httptest.NewRecorder(), r))

	after, err := models.FindOAuthServerAuthorizationByID(ts.DB, authz.AuthorizationID)
	require.NoError(ts.T(), err)
	require.Equal(ts.T(), models.OAuthServerAuthorizationApproved, after.Status, "auto-approved as before")

	second := ts.pendingFlowAuthorization(user, client, appResource, "mcp:read")
	w, err := ts.consent(user, second, "approve", nil)
	require.NoError(ts.T(), err)
	resp := ts.exchangeFor(client, codeOf(ts, w), appResource)
	require.NotContains(ts.T(), resp, "scope", "the token response is unchanged for a resource with no policy")
}

func (ts *OAuthClientTestSuite) exchangeFor(client *models.OAuthServerClient, code, resource string) map[string]interface{} {
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", nil)
	r = r.WithContext(shared.WithOAuthServerClient(r.Context(), client))
	w := httptest.NewRecorder()
	err := ts.Server.handleAuthorizationCodeGrant(r.Context(), w, r, &OAuthTokenParams{
		GrantType: "authorization_code", Code: code, CodeVerifier: flowVerifier,
		RedirectURI: "https://example.com/callback", Resource: resource,
	})
	require.NoError(ts.T(), err)
	return decodeTokenResponse(ts, w)
}
