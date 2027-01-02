package oauthserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/shared"
	"github.com/supatype/server/internal/auth/storage"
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

// openTwice has one person open an authorization twice, both requests waiting for its row before
// either goes on.
func (ts *OAuthClientTestSuite) openTwice(user *models.User, authz *models.OAuthServerAuthorization) (bodies []ConsentResponse, errs []error) {
	type answer struct {
		w   *httptest.ResponseRecorder
		err error
	}
	answers := make(chan answer, 2)
	require.NoError(ts.T(), ts.DB.Transaction(func(tx *storage.Connection) error {
		if err := tx.RawQuery("SELECT id FROM oauth_authorizations WHERE id = ? FOR UPDATE", authz.ID).Exec(); err != nil {
			return err
		}
		for range 2 {
			go func() {
				w, err := ts.openAuthorization(user, authz.AuthorizationID)
				answers <- answer{w, err}
			}()
		}
		ts.awaitLockWaiters(2)
		return nil
	}))
	for range 2 {
		a := <-answers
		if a.err != nil {
			errs = append(errs, a.err)
			continue
		}
		var body ConsentResponse
		require.NoError(ts.T(), json.Unmarshal(a.w.Body.Bytes(), &body))
		bodies = append(bodies, body)
	}
	return bodies, errs
}

// awaitLockWaiters waits until n sessions in this database are blocked on a lock.
func (ts *OAuthClientTestSuite) awaitLockWaiters(n int) {
	require.Eventually(ts.T(), func() bool {
		var row struct {
			Waiting int `db:"waiting"`
		}
		err := ts.DB.RawQuery(`SELECT count(*) AS waiting FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'`).First(&row)
		return err == nil && row.Waiting >= n
	}, 10*time.Second, 20*time.Millisecond, "fewer than %d sessions waited on a lock", n)
}

// A page that loads an authorization twice for the same person gets its details both times, until it
// is answered. One that an earlier consent answers gives one code, and that code works.
func (ts *OAuthClientTestSuite) TestOneAuthorizationOpenedTwiceByOnePerson() {
	user := ts.createTestUser("reload@example.com")
	client, _ := ts.createTestOAuthClient()
	bodies, errs := ts.openTwice(user, ts.pendingFlowAuthorization(nil, client, appResource, "mcp:read"))
	require.Empty(ts.T(), errs)
	require.Len(ts.T(), bodies, 2)

	ts.createTestConsent(user.ID.String(), client.ID.String(), []string{"mcp:read"})
	bodies, errs = ts.openTwice(user, ts.pendingFlowAuthorization(nil, client, appResource, "mcp:read"))
	require.Len(ts.T(), bodies, 1, "one authorization gave more than one code")
	require.Len(ts.T(), errs, 1)
	require.ErrorContains(ts.T(), errs[0], "no longer pending")
	redirect, err := url.Parse(bodies[0].RedirectURL)
	require.NoError(ts.T(), err)
	_, err = ts.redeem(client, redirect.Query().Get("code"))
	require.NoError(ts.T(), err)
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
