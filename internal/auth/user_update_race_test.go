package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/crypto"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
)

// updateDuring sends PUT /user while change holds the user's row, and returns the answer to it.
func (r *sessionRig) updateDuring(accessToken string, body map[string]any, change func(*storage.Connection) error) *httptest.ResponseRecorder {
	r.t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	require.NoError(r.t, r.api.db.Transaction(func(tx *storage.Connection) error {
		if err := change(tx); err != nil {
			return err
		}
		go func() { done <- r.do(http.MethodPut, "/user", accessToken, body) }()
		r.awaitLockWaiter()
		return nil
	}))
	return <-done
}

func (r *sessionRig) withNewPassword(u *models.User, password string) *models.User {
	r.t.Helper()
	changed := r.reload(u)
	require.NoError(r.t, changed.SetPassword(context.Background(), password, false, "", ""))
	return changed
}

func (r *sessionRig) passwordIs(u *models.User, password string) bool {
	r.t.Helper()
	ok, _, err := r.reload(u).Authenticate(context.Background(), r.api.db, password, r.config.Security.DBEncryption.DecryptionKeys, false, "")
	require.NoError(r.t, err)
	return ok
}

// A session that ended while its request waited changes nothing.
func TestUserUpdateFromASessionThatEnded(t *testing.T) {
	r := newMailRig(t)
	u := r.user("update@example.com")
	for _, body := range []map[string]any{{"password": "a third password"}, {"data": map[string]any{"note": "late"}}} {
		token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
		changed := r.withNewPassword(u, "a second password")
		w := r.updateDuring(token.Token, body, func(tx *storage.Connection) error { return changed.UpdatePassword(tx, nil) })
		r.requireRefused(w, apierrors.ErrorCodeSessionNotFound, "update")
		require.True(t, r.passwordIs(u, "a second password"))
		require.NotContains(t, r.reload(u).UserMetaData, "note")
	}
}

// The current password is the one the account has when the new one is stored.
func TestUserUpdateChecksTheCurrentPasswordAgain(t *testing.T) {
	r := newMailRig(t)
	r.config.Security.UpdatePasswordRequireCurrentPassword = true
	u := r.user("update@example.com")
	token, session := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	change := func(current string) *httptest.ResponseRecorder {
		changed := r.withNewPassword(u, "a second password")
		return r.updateDuring(token.Token, map[string]any{"password": "a third password", "current_password": current},
			func(tx *storage.Connection) error { return changed.UpdatePassword(tx, &session.ID) })
	}
	w := change(sessionRulesPassword)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Equal(t, string(apierrors.ErrorCodeCurrentPasswordMismatch), responseErrorCode(w))
	require.True(t, r.passwordIs(u, "a second password"))

	w = change("a second password")
	require.Equal(t, http.StatusOK, w.Code, "the same password stored again: %s", w.Body.String())
	require.True(t, r.passwordIs(u, "a third password"))
}

// A reauthentication code answers once, and only while it is the one on the account.
func TestUserUpdateChecksTheReauthenticationCodeAgain(t *testing.T) {
	r := newMailRig(t)
	r.config.Security.UpdatePasswordRequireReauthentication = true
	u := r.user("update@example.com")
	token, session := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	require.NoError(t, r.api.db.RawQuery("UPDATE sessions SET created_at = ? WHERE id = ?", time.Now().Add(-48*time.Hour), session.ID).Exec())
	giveCode := func() {
		now := time.Now()
		u = r.reload(u)
		u.ReauthenticationToken, u.ReauthenticationSentAt = crypto.GenerateTokenHash(u.GetEmail(), "123456"), &now
		require.NoError(t, r.api.db.UpdateOnly(u, "reauthentication_token", "reauthentication_sent_at"))
	}
	body := func(password string) map[string]any { return map[string]any{"password": password, "nonce": "123456"} }

	giveCode()
	used := r.reload(u)
	w := r.updateDuring(token.Token, body("a second password"), used.ClearPendingTokens)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	require.Equal(t, string(apierrors.ErrorCodeReauthenticationNotValid), responseErrorCode(w))
	require.True(t, r.passwordIs(u, sessionRulesPassword))

	giveCode()
	require.Equal(t, http.StatusOK, r.do(http.MethodPut, "/user", token.Token, body("a second password")).Code)
	w = r.do(http.MethodPut, "/user", token.Token, body("a third password"))
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, "the code again: %s", w.Body.String())
}

// The rules on what may change are kept for the account as it is when the change is made.
func TestUserUpdateChecksTheSecondFactorAgain(t *testing.T) {
	r := newMailRig(t)
	u := r.user("update@example.com")
	token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	w := r.updateDuring(token.Token, map[string]any{"password": "a second password"}, func(tx *storage.Connection) error {
		if _, err := models.LockUserAgainstChange(tx, u.ID); err != nil {
			return err
		}
		return tx.Create(models.NewFactor(u, "app", models.TOTP, models.FactorStateVerified))
	})
	require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
	require.Equal(t, string(apierrors.ErrorCodeInsufficientAAL), responseErrorCode(w))
}

// A signed token that names no session is answered by the rules, not by a fault.
func TestUserUpdateWithoutASession(t *testing.T) {
	r := newMailRig(t)
	u := r.user("update@example.com")
	token := r.sign(map[string]any{"sub": u.ID.String(), "aud": r.config.JWT.Aud, "role": "authenticated"})
	r.config.Security.UpdatePasswordRequireCurrentPassword = true
	w := r.do(http.MethodPut, "/user", token, map[string]any{"password": "a second password"})
	require.Equal(t, string(apierrors.ErrorCodeCurrentPasswordRequired), responseErrorCode(w), w.Body.String())
	require.NoError(t, r.api.db.Create(models.NewFactor(u, "app", models.TOTP, models.FactorStateVerified)))
	w = r.do(http.MethodPut, "/user", token, map[string]any{"password": "a second password"})
	require.Equal(t, string(apierrors.ErrorCodeInsufficientAAL), responseErrorCode(w), w.Body.String())
}
