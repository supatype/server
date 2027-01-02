package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	"github.com/supatype/server/internal/auth/crypto"
	"github.com/supatype/server/internal/auth/models"
)

const unverifiedEmail = "unverified@example.com"

// allowUnverified starts a provider and lets people in with an email it has not
// verified.
func (ts *ExternalTestSuite) allowUnverified(allow bool) {
	server := ts.stubProvider()
	previous := ts.Config.Mailer.AllowUnverifiedEmailSignIns
	ts.T().Cleanup(func() {
		server.Close()
		ts.Config.Mailer.AllowUnverifiedEmailSignIns = previous
	})
	ts.Config.Mailer.AllowUnverifiedEmailSignIns = allow
}

// providerSession signs in with the unverified provider account and returns the
// access token, blank when there is none.
func (ts *ExternalTestSuite) providerSession() string {
	fragment, err := url.ParseQuery(ts.githubSignIn("unverified").Fragment)
	ts.Require().NoError(err)
	return fragment.Get("access_token")
}

func (ts *ExternalTestSuite) send(method, path, bearer string, body map[string]interface{}) *httptest.ResponseRecorder {
	raw, err := json.Marshal(body)
	ts.Require().NoError(err)
	req := httptest.NewRequest(method, "http://localhost"+path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	ts.API.handler.ServeHTTP(w, req)
	return w
}

func (ts *ExternalTestSuite) providerAccount() *models.User {
	u, err := models.FindUserByEmailAndAudience(ts.API.db, unverifiedEmail, ts.Config.JWT.Aud)
	ts.Require().NoError(err)
	return u
}

func providersOf(u *models.User) []string {
	names := []string{}
	for _, identity := range u.Identities {
		names = append(names, identity.Provider)
	}
	return names
}

// enterCode puts a known code in place of the one that was mailed and enters it.
func (ts *ExternalTestSuite) enterCode(u *models.User, tokenType models.OneTimeTokenType) {
	hash := crypto.GenerateTokenHash(unverifiedEmail, confirmationOTP)
	now := time.Now()
	columns := []string{"confirmation_token", "confirmation_sent_at"}
	if tokenType == models.RecoveryToken {
		u.RecoveryToken, u.RecoverySentAt = hash, &now
		columns = []string{"recovery_token", "recovery_sent_at"}
	} else {
		u.ConfirmationToken, u.ConfirmationSentAt = hash, &now
	}
	ts.Require().NoError(ts.API.db.UpdateOnly(u, columns...))
	ts.Require().NoError(models.CreateOneTimeToken(ts.API.db, u.ID, unverifiedEmail, hash, tokenType))
	w := ts.send(http.MethodPost, "/verify", "", map[string]interface{}{"type": "email", "email": unverifiedEmail, "token": confirmationOTP})
	ts.Require().Equal(http.StatusOK, w.Code, w.Body.String())
}

// Where an unverified provider email may sign in, the account is its owner's. A
// request anyone can make with the address alone does not change it.
func (ts *ExternalTestSuite) TestRequestsLeaveAccountInUseThroughProvider() {
	for _, path := range []string{"/signup", "/otp", "/magiclink", "/recover", "/resend"} {
		ts.Run(path, func() {
			ts.SetupTest()
			ts.allowUnverified(true)
			token := ts.providerSession()
			ts.Require().NotEmpty(token)
			before := ts.providerAccount()

			w := ts.send(http.MethodPost, path, "", map[string]interface{}{"email": unverifiedEmail, "password": "another-password-1", "type": "signup"})
			ts.Equal(http.StatusOK, w.Code, w.Body.String())

			after := ts.providerAccount()
			ts.Equal([]string{"github"}, providersOf(after))
			ts.Equal(before.UserMetaData, after.UserMetaData)
			ts.Equal(http.StatusOK, ts.send(http.MethodGet, "/user", token, nil).Code)
			ts.NotEmpty(ts.providerSession())
			ts.Equal(before.ID, ts.providerAccount().ID)
		})
	}
}

// A sign-up is answered as it is for a confirmed account, and neither it nor a
// resend mails a link that would confirm the account with its provider.
func (ts *ExternalTestSuite) TestSignupForAccountInUseThroughProviderSendsNothing() {
	ts.allowUnverified(true)
	ts.Require().NotEmpty(ts.providerSession())
	before := ts.providerAccount()
	for _, path := range []string{"/signup", "/resend"} {
		w := ts.send(http.MethodPost, path, "", map[string]interface{}{"email": unverifiedEmail, "password": "another-password-1", "type": "signup"})
		ts.Require().Equal(http.StatusOK, w.Code, w.Body.String())
		ts.NotContains(w.Body.String(), before.ID.String())
		ts.Equal(before.ConfirmationToken, ts.providerAccount().ConfirmationToken, path)
	}
}

// Whoever proves they hold the email gets the account with nothing in it that
// was set up through a provider that had not verified the email.
func (ts *ExternalTestSuite) TestProvingEmailEndsUnverifiedProvider() {
	for _, path := range []string{"/otp", "/recover"} {
		for _, allow := range []bool{true, false} {
			ts.Run(path, func() {
				ts.SetupTest()
				ts.allowUnverified(allow)
				token := ts.providerSession()
				ts.Equal(allow, token != "")
				account := ts.providerAccount()
				if allow {
					w := ts.send(http.MethodPut, "/user", token, map[string]interface{}{"password": "provider-password-1"})
					ts.Require().Equal(http.StatusOK, w.Code, w.Body.String())
				}

				w := ts.send(http.MethodPost, path, "", map[string]interface{}{"email": unverifiedEmail})
				ts.Require().Equal(http.StatusOK, w.Code, w.Body.String())
				sent, tokenType := ts.providerAccount(), models.RecoveryToken
				if path == "/otp" && !allow {
					tokenType = models.ConfirmationToken
				}
				ts.enterCode(sent, tokenType)

				after := ts.providerAccount()
				ts.Equal(account.ID, after.ID)
				ts.True(after.IsConfirmed())
				ts.Equal([]string{"email"}, providersOf(after))
				ts.Equal([]interface{}{"email"}, after.AppMetaData["providers"])
				ts.False(after.HasPassword())
				if allow {
					ts.NotEqual(http.StatusOK, ts.send(http.MethodGet, "/user", token, nil).Code)
				}
				ts.githubSignIn("unverified")
				ts.Equal([]string{"email"}, providersOf(ts.providerAccount()))
			})
		}
	}
}

// anonymousWithProvider signs in anonymously and links the unverified provider
// account, which gives the anonymous account its email. It returns the session.
func (ts *ExternalTestSuite) anonymousWithProvider() string {
	ts.allowUnverified(false)
	anonymous, linking := ts.Config.External.AnonymousUsers.Enabled, ts.Config.Security.ManualLinkingEnabled
	ts.T().Cleanup(func() {
		ts.Config.External.AnonymousUsers.Enabled, ts.Config.Security.ManualLinkingEnabled = anonymous, linking
	})
	ts.Config.External.AnonymousUsers.Enabled, ts.Config.Security.ManualLinkingEnabled = true, true
	token := decodeToken(ts.T(), ts.send(http.MethodPost, "/signup", "", map[string]interface{}{})).Token
	ts.linkProvider(token)
	return token
}

func (ts *ExternalTestSuite) linkProvider(token string) {
	w := ts.send(http.MethodGet, "/user/identities/authorize?provider=github&skip_http_redirect=true", token, nil)
	ts.Require().Equal(http.StatusOK, w.Code, w.Body.String())
	var start struct{ URL string }
	ts.Require().NoError(json.Unmarshal(w.Body.Bytes(), &start))
	u, err := url.Parse(start.URL)
	ts.Require().NoError(err)
	ts.providerCallback("unverified", u.Query().Get("state"))
}

// An anonymous account that named an email without proving it goes to whoever
// proves it, with nothing the anonymous session set up, before the request or
// between it and the code.
func (ts *ExternalTestSuite) TestProvingEmailEndsAnonymousSession() {
	for _, path := range []string{"/signup", "/otp", "/magiclink"} {
		for _, prove := range []models.OneTimeTokenType{models.ConfirmationToken, models.RecoveryToken} {
			ts.Run(path, func() {
				ts.SetupTest()
				token := ts.anonymousWithProvider()
				account := ts.providerAccount()
				w := ts.send(http.MethodPost, path, "", map[string]interface{}{"email": unverifiedEmail, "password": "owners-password-1"})
				ts.Require().Equal(http.StatusOK, w.Code, w.Body.String())
				ts.linkProvider(token)
				w = ts.send(http.MethodPut, "/user", token, map[string]interface{}{"email": unverifiedEmail, "password": "anonymous-password-1"})
				ts.Require().Equal(http.StatusOK, w.Code, w.Body.String())

				for _, identity := range ts.providerAccount().Identities {
					if identity.Provider == "email" {
						w = ts.send(http.MethodDelete, "/user/identities/"+identity.ID.String(), token, nil)
						ts.Equal(http.StatusUnprocessableEntity, w.Code, w.Body.String())
					}
				}

				ts.enterCode(ts.providerAccount(), prove)

				after := ts.providerAccount()
				ts.Equal(account.ID, after.ID)
				ts.NotEqual(http.StatusOK, ts.send(http.MethodGet, "/user", token, nil).Code)
				ts.False(after.HasPassword())
				ts.False(after.IsAnonymous)
				ts.Equal([]string{"email"}, providersOf(after))
			})
		}
	}
}

// The link sent for the linking itself is the anonymous person's own.
func (ts *ExternalTestSuite) TestLinkConfirmationKeepsAnonymousSession() {
	token := ts.anonymousWithProvider()
	ts.enterCode(ts.providerAccount(), models.ConfirmationToken)
	ts.Equal(http.StatusOK, ts.send(http.MethodGet, "/user", token, nil).Code)
	ts.Equal([]string{"github"}, providersOf(ts.providerAccount()))
}

// The link the provider sign-in itself sends confirms the account as it is.
func (ts *ExternalTestSuite) TestProviderConfirmationKeepsProvider() {
	ts.allowUnverified(true)
	ts.Require().NotEmpty(ts.providerSession())
	ts.enterCode(ts.providerAccount(), models.ConfirmationToken)
	after := ts.providerAccount()
	ts.True(after.IsConfirmed())
	ts.Equal([]string{"github"}, providersOf(after))
}
