package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
)

const clientReturn = "https://client.example.com/callback"

// clientRig is a session rig with the OAuth server on and one public client.
func clientRig(t *testing.T) (*sessionRig, *models.OAuthServerClient) {
	t.Helper()
	r := newSessionRig(t, func(c *conf.GlobalConfiguration) {
		allAccountFeatures(c)
		c.External.Email.Enabled = true
	})
	name := "Client"
	client := &models.OAuthServerClient{
		ID: uuid.Must(uuid.NewV4()), ClientName: &name, GrantTypes: "authorization_code,refresh_token",
		RegistrationType: "dynamic", ClientType: models.OAuthServerClientTypePublic,
		RedirectURIs: clientReturn, TokenEndpointAuthMethod: models.TokenEndpointAuthMethodNone,
	}
	require.NoError(t, models.CreateOAuthServerClient(r.api.db, client))
	return r, client
}

// askedBy is an authorization the client asked for and u has opened but not answered.
func (r *sessionRig) askedBy(client *models.OAuthServerClient, u *models.User) *models.OAuthServerAuthorization {
	r.t.Helper()
	authorization := models.NewOAuthServerAuthorization(models.NewOAuthServerAuthorizationParams{
		ClientID: client.ID, RedirectURI: clientReturn, Scope: "email", TTL: 10 * time.Minute,
	})
	require.NoError(r.t, models.CreateOAuthServerAuthorization(r.api.db, authorization))
	require.NoError(r.t, authorization.SetUser(r.api.db, u.ID))
	return authorization
}

// clientCode is the code the client holds once u has approved.
func (r *sessionRig) clientCode(client *models.OAuthServerClient, u *models.User) string {
	r.t.Helper()
	authorization := r.askedBy(client, u)
	require.NoError(r.t, authorization.Approve(r.api.db))
	return *authorization.AuthorizationCode
}

func (r *sessionRig) clientToken(client *models.OAuthServerClient, grant url.Values) *httptest.ResponseRecorder {
	grant.Set("client_id", client.ID.String())
	req := httptest.NewRequest(http.MethodPost, "http://localhost/oauth/token", strings.NewReader(grant.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	r.api.handler.ServeHTTP(w, req)
	return w
}

func (r *sessionRig) redeemClientCode(client *models.OAuthServerClient, code string) *httptest.ResponseRecorder {
	return r.clientToken(client, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {clientReturn}})
}

// A code a client holds lasts as long as the session it would have opened: both end when the user's
// sessions do, and neither ends when only an address is replaced.
func TestClientCodeEndsWhenTheClientsSessionsDo(t *testing.T) {
	for name, change := range accountChanges() {
		t.Run(name, func(t *testing.T) {
			r, client := clientRig(t)
			u, other := r.user("grantor@example.com"), r.user("other@example.com")
			open := decodeToken(t, r.redeemClientCode(client, r.clientCode(client, u)))
			code, othersCode, unanswered := r.clientCode(client, u), r.clientCode(client, other), r.askedBy(client, u)
			requireDone(t, change(r, u))

			want := http.StatusBadRequest
			if name == "email replaced" {
				want = http.StatusOK
			}
			w := r.clientToken(client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {open.RefreshToken}})
			require.Equal(t, want, w.Code, "session: %s", w.Body.String())
			w = r.redeemClientCode(client, code)
			require.Equal(t, want, w.Code, "code: %s", w.Body.String())

			require.Equal(t, http.StatusOK, r.redeemClientCode(client, othersCode).Code, "another user's code")
			kept, err := models.FindOAuthServerAuthorizationByID(r.api.db, unanswered.AuthorizationID)
			require.NoError(t, err)
			require.Equal(t, models.OAuthServerAuthorizationPending, kept.Status)
		})
	}
}

// Revoking a client's grant ends the code it holds with its sessions, and no other client's.
func TestClientCodeEndsWithItsGrant(t *testing.T) {
	r, client := clientRig(t)
	u := r.user("grantor@example.com")
	another := *client
	another.ID = uuid.Must(uuid.NewV4())
	require.NoError(t, models.CreateOAuthServerClient(r.api.db, &another))
	require.NoError(t, models.UpsertOAuthServerConsent(r.api.db, models.NewOAuthServerConsent(u.ID, client.ID, []string{"email"})))
	token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	code, anothersCode, unanswered := r.clientCode(client, u), r.clientCode(&another, u), r.askedBy(client, u)

	requireDone(t, r.do(http.MethodDelete, "/user/oauth/grants?client_id="+client.ID.String(), token.Token, nil))
	w := r.redeemClientCode(client, code)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Equal(t, http.StatusOK, r.redeemClientCode(&another, anothersCode).Code, "another client's code")
	kept, err := models.FindOAuthServerAuthorizationByID(r.api.db, unanswered.AuthorizationID)
	require.NoError(t, err)
	require.Equal(t, models.OAuthServerAuthorizationPending, kept.Status)
}

// A code being redeemed while the password changes gives no session that outlives the change.
func TestClientCodeRedeemedDuringAPasswordChange(t *testing.T) {
	r, client := clientRig(t)
	u := r.user("grantor@example.com")
	code := r.clientCode(client, u)
	changed := r.reload(u)
	require.NoError(t, changed.SetPassword(context.Background(), "a different password", false, "", ""))
	done := make(chan *httptest.ResponseRecorder, 1)
	require.NoError(t, r.api.db.Transaction(func(tx *storage.Connection) error {
		if err := changed.UpdatePassword(tx, nil); err != nil {
			return err
		}
		go func() { done <- r.redeemClientCode(client, code) }()
		r.awaitLockWaiter()
		return nil
	}))
	w := <-done
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	sessions, err := models.FindAllSessionsForUser(r.api.db, u.ID, false)
	require.NoError(t, err)
	require.Empty(t, sessions)
}

// The authorization is locked before its user on both sides, so a password change that arrives while
// a code is redeemed waits, and then ends the session the code opened.
func TestPasswordChangeDuringAClientCodeRedemption(t *testing.T) {
	r, client := clientRig(t)
	u := r.user("grantor@example.com")
	r.clientCode(client, u)
	done := make(chan *httptest.ResponseRecorder, 1)
	require.NoError(t, r.api.db.Transaction(func(tx *storage.Connection) error {
		if err := tx.RawQuery("SELECT id FROM oauth_authorizations WHERE user_id = ? FOR UPDATE", u.ID).Exec(); err != nil {
			return err
		}
		go func() { done <- accountChanges()["password set by admin"](r, u) }()
		r.awaitLockWaiter()
		user, err := models.LockUserAgainstChange(tx, u.ID)
		if err != nil {
			return err
		}
		grant := models.GrantParams{OAuthClientID: &client.ID}
		_, err = r.api.issueRefreshToken(httptest.NewRequest(http.MethodPost, "/oauth/token", nil), http.Header{}, tx, user, models.OAuthProviderAuthorizationCode, grant)
		return err
	}))
	requireDone(t, <-done)
	sessions, err := models.FindAllSessionsForUser(r.api.db, u.ID, false)
	require.NoError(t, err)
	require.Empty(t, sessions)
}
