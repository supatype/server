package oauthserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/shared"
)

const onceRounds = 60

// together starts every call at the same moment and waits for them all.
func together(calls ...func()) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, call := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			call()
		}()
	}
	close(start)
	wg.Wait()
}

func (ts *OAuthClientTestSuite) openAuthorization(user *models.User, id string) (*httptest.ResponseRecorder, error) {
	r := httptest.NewRequest(http.MethodGet, "/oauth/authorizations/"+id, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("authorization_id", id)
	r = r.WithContext(shared.WithUser(context.WithValue(r.Context(), chi.RouteCtxKey, rctx), user))
	w := httptest.NewRecorder()
	return w, ts.Server.OAuthServerGetAuthorization(w, r)
}

func (ts *OAuthClientTestSuite) redeem(client *models.OAuthServerClient, code string) (*httptest.ResponseRecorder, error) {
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", nil)
	r = r.WithContext(shared.WithOAuthServerClient(r.Context(), client))
	w := httptest.NewRecorder()
	return w, ts.Server.handleAuthorizationCodeGrant(r.Context(), w, r, &OAuthTokenParams{
		GrantType: "authorization_code", Code: code, CodeVerifier: flowVerifier,
		RedirectURI: "https://example.com/callback", Resource: appResource,
	})
}

// An authorization opened by two people at once belongs to one of them.
func (ts *OAuthClientTestSuite) TestAuthorizationHasOneOwner() {
	one := ts.createTestUser("one@example.com")
	two := ts.createTestUser("two@example.com")
	client, _ := ts.createTestOAuthClient()
	ts.createTestConsent(one.ID.String(), client.ID.String(), []string{"mcp:read"})

	both, mismatched := 0, 0
	for range onceRounds {
		authz := ts.pendingFlowAuthorization(nil, client, appResource, "mcp:read")
		var oneW *httptest.ResponseRecorder
		var oneErr, twoErr error
		together(
			func() { _, twoErr = ts.openAuthorization(two, authz.AuthorizationID) },
			func() { oneW, oneErr = ts.openAuthorization(one, authz.AuthorizationID) },
		)
		if oneErr == nil && twoErr == nil {
			both++
		}
		if oneErr != nil {
			continue
		}
		var out ConsentResponse
		require.NoError(ts.T(), json.Unmarshal(oneW.Body.Bytes(), &out))
		u, err := url.Parse(out.RedirectURL)
		require.NoError(ts.T(), err)
		w, err := ts.redeem(client, u.Query().Get("code"))
		require.NoError(ts.T(), err)
		claims := &v0hooks.AccessTokenClaims{}
		_, _, err = jwt.NewParser().ParseUnverified(decodeTokenResponse(ts, w)["access_token"].(string), claims)
		require.NoError(ts.T(), err)
		if claims.Subject != one.ID.String() {
			mismatched++
		}
	}
	require.Zero(ts.T(), mismatched)
	require.Zero(ts.T(), both)
}

// One code redeemed twice at once gives one set of tokens.
func (ts *OAuthClientTestSuite) TestOneCodeRedeemedTwiceAtOnce() {
	user := ts.createTestUser("twice@example.com")
	client, _ := ts.createTestOAuthClient()
	twice := 0
	for range onceRounds {
		authz := ts.pendingFlowAuthorization(user, client, appResource, "mcp:read")
		require.NoError(ts.T(), authz.Approve(ts.DB))
		code := *authz.AuthorizationCode
		var first, second error
		together(
			func() { _, first = ts.redeem(client, code) },
			func() { _, second = ts.redeem(client, code) },
		)
		require.True(ts.T(), first == nil || second == nil, "neither redeemed: %v, %v", first, second)
		if first == nil && second == nil {
			twice++
		}
	}
	require.Zero(ts.T(), twice, "one code gave two sets of tokens")
}

// A page that loads an authorization twice for the same person gets its details both times.
func (ts *OAuthClientTestSuite) TestOneAuthorizationOpenedTwiceByOnePerson() {
	user := ts.createTestUser("reload@example.com")
	client, _ := ts.createTestOAuthClient()
	for range onceRounds {
		authz := ts.pendingFlowAuthorization(nil, client, appResource, "mcp:read")
		var first, second error
		together(
			func() { _, first = ts.openAuthorization(user, authz.AuthorizationID) },
			func() { _, second = ts.openAuthorization(user, authz.AuthorizationID) },
		)
		require.NoError(ts.T(), first)
		require.NoError(ts.T(), second)
	}
}

// An authorization answered yes and no at once takes one answer.
func (ts *OAuthClientTestSuite) TestOneAuthorizationAnsweredTwiceAtOnce() {
	user := ts.createTestUser("answers@example.com")
	client, _ := ts.createTestOAuthClient()
	both := 0
	for range onceRounds {
		authz := ts.pendingFlowAuthorization(user, client, appResource, "mcp:read")
		var yes, no error
		together(
			func() { _, yes = ts.consent(user, authz, "approve", nil) },
			func() { _, no = ts.consent(user, authz, "deny", nil) },
		)
		require.True(ts.T(), yes == nil || no == nil, "neither answer was taken: %v, %v", yes, no)
		if yes == nil && no == nil {
			both++
		}
	}
	require.Zero(ts.T(), both, "both answers were taken")
}
