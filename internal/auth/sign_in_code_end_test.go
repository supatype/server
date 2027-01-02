package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
)

// accountChanges are the changes that end what was started for the account before them.
func accountChanges() map[string]func(*sessionRig, *models.User) *httptest.ResponseRecorder {
	admin := func(method string, body map[string]any) func(*sessionRig, *models.User) *httptest.ResponseRecorder {
		return func(r *sessionRig, u *models.User) *httptest.ResponseRecorder {
			return r.do(method, "/admin/users/"+u.ID.String(), r.serviceRole(), body)
		}
	}
	asUser := func(method, path string, body map[string]any) func(*sessionRig, *models.User) *httptest.ResponseRecorder {
		return func(r *sessionRig, u *models.User) *httptest.ResponseRecorder {
			token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
			return r.do(method, path, token.Token, body)
		}
	}
	return map[string]func(*sessionRig, *models.User) *httptest.ResponseRecorder{
		"soft delete":           admin(http.MethodDelete, map[string]any{"should_soft_delete": true}),
		"email replaced":        admin(http.MethodPut, map[string]any{"email": "replaced@example.com"}),
		"password set by admin": admin(http.MethodPut, map[string]any{"password": "a different password"}),
		"own password changed":  asUser(http.MethodPut, "/user", map[string]any{"password": "a different password"}),
		"signed out everywhere": asUser(http.MethodPost, "/logout", nil),
	}
}

func requireDone(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, w.Code, w.Body.String())
}

// A sign-in code lasts no longer than the sessions of the account as it was when the code was given.
func TestSignInCodeEndsWithTheSessions(t *testing.T) {
	for name, change := range accountChanges() {
		t.Run(name, func(t *testing.T) {
			r := newMailRig(t)
			u := r.user("coded@example.com")
			code := r.recoveryCode(u)
			requireDone(t, change(r, u))

			w := r.redeemCode(code)
			require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
			require.Equal(t, string(apierrors.ErrorCodeFlowStateNotFound), responseErrorCode(w))
		})
	}
}

// A code is not redeemed for an account that may not sign in now.
func TestSignInCodeIsRefusedForABannedUser(t *testing.T) {
	r := newMailRig(t)
	u := r.user("coded@example.com")
	code := r.recoveryCode(u)
	requireDone(t, r.do(http.MethodPut, "/admin/users/"+u.ID.String(), r.serviceRole(), map[string]any{"ban_duration": "24h"}))
	r.requireRefused(r.redeemCode(code), apierrors.ErrorCodeUserBanned, "code")
}

// A code being redeemed while the password changes gives no session that outlives the change.
func TestSignInCodeRedeemedDuringAPasswordChange(t *testing.T) {
	r := newMailRig(t)
	u := r.user("coded@example.com")
	code := r.recoveryCode(u)
	changed := r.reload(u)
	require.NoError(t, changed.SetPassword(context.Background(), "a different password", false, "", ""))
	done := make(chan *httptest.ResponseRecorder, 1)
	require.NoError(t, r.api.db.Transaction(func(tx *storage.Connection) error {
		if err := changed.UpdatePassword(tx, nil); err != nil {
			return err
		}
		go func() { done <- r.redeemCode(code) }()
		r.awaitLockWaiter()
		return nil
	}))
	require.Equal(t, http.StatusNotFound, (<-done).Code)
	sessions, err := models.FindAllSessionsForUser(r.api.db, u.ID, false)
	require.NoError(t, err)
	require.Empty(t, sessions)
}

// What has given no code yet goes on: a link waiting in an inbox when its owner signs out, and a
// sign-in still at the provider when they change their password.
func TestSignInsWithoutACodeYetGoOn(t *testing.T) {
	r := newMailRig(t)
	u := r.user("coded@example.com")
	r.githubAnswers(u.GetEmail())
	changes := accountChanges()

	link := r.recoveryLink(u)
	requireDone(t, changes["signed out everywhere"](r, u))
	code := r.redirectParams(r.do(http.MethodGet, link, "", nil)).Get("code")
	require.Equal(t, http.StatusOK, r.redeemCode(code).Code)

	started := r.do(http.MethodGet, "/authorize?provider=github", "", nil)
	requireDone(t, changes["own password changed"](r, u))
	require.NotEmpty(t, r.finishAtGithub(started.Header().Get("Location")).Get("access_token"))
}

// An account removed outright answers like a code that is gone.
func TestSignInCodeOfARemovedUser(t *testing.T) {
	r := newMailRig(t)
	u := r.user("coded@example.com")
	code := r.recoveryCode(u)
	requireDone(t, r.do(http.MethodDelete, "/admin/users/"+u.ID.String(), r.serviceRole(), nil))
	w := r.redeemCode(code)
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
}

// A code given by an SSO provider ends with the sessions like any other.
func (ts *SAMLACSTestSuite) TestSSOSignInCodeEndsWithTheSessions() {
	fields := pkceBody(map[string]any{})
	location := ts.spLogin(fields, ts.victimAssertion("code-ends"))
	code := location.Query().Get("code")
	ts.Require().NotEmpty(code, location.String())
	flowState, err := models.FindFlowStateByAuthCode(ts.API.db, code)
	ts.Require().NoError(err)
	ts.Require().NotNil(flowState.UserID)
	ts.Require().NoError(models.Logout(ts.API.db, *flowState.UserID))

	_, err = models.FindFlowStateByAuthCode(ts.API.db, code)
	ts.True(models.IsNotFoundError(err), "%v", err)
}

// Nobody else's sign-ins are touched.
func TestEndingSignInsIsPerUser(t *testing.T) {
	r := newMailRig(t)
	one, two := r.user("one@example.com"), r.user("two@example.com")
	code := r.recoveryCode(two)
	require.NoError(t, models.Logout(r.api.db, one.ID))
	require.NoError(t, models.Logout(r.api.db, uuid.Nil))
	require.Equal(t, http.StatusOK, r.redeemCode(code).Code)
}

// A code given out while a password change waits for the user ends with the change.
func TestSignInCodeGivenDuringAPasswordChange(t *testing.T) {
	r := newMailRig(t)
	u := r.user("coded@example.com")
	r.recoveryLink(u)
	flowState, err := models.FindFlowStateByUserID(r.api.db, u.ID.String(), models.Recovery)
	require.NoError(t, err)
	done := make(chan *httptest.ResponseRecorder, 1)
	require.NoError(t, r.api.db.Transaction(func(tx *storage.Connection) error {
		if _, err := models.LockUserAgainstChange(tx, u.ID); err != nil {
			return err
		}
		if err := flowState.RecordAuthCodeIssuedAtTime(tx); err != nil {
			return err
		}
		go func() { done <- accountChanges()["password set by admin"](r, u) }()
		r.awaitLockWaiter()
		return nil
	}))
	requireDone(t, <-done)
	require.Equal(t, http.StatusNotFound, r.redeemCode(*flowState.AuthCode).Code)
}
