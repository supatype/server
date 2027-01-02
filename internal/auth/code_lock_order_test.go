package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
)

const emailedToken = "a-token-hash-from-an-email"

// codeHolder is an account that a provider made without confirming its email. It has a sign-in code
// of its own, one that a client holds, and an emailed token of this type.
func (r *sessionRig) codeHolder(client *models.OAuthServerClient, tokenType models.OneTimeTokenType) *models.User {
	r.t.Helper()
	db, now := r.api.db, time.Now()
	u := r.user("holder@example.com")
	identity, err := models.NewIdentity(u, "github", map[string]any{"sub": "holder", "email": u.GetEmail()})
	require.NoError(r.t, err)
	require.NoError(r.t, db.Create(identity))
	r.clientCode(client, u)
	flowState, err := generateFlowState(db, "github", models.OAuth, "s256", mailRigVerifier, &u.ID)
	require.NoError(r.t, err)
	require.NoError(r.t, flowState.RecordAuthCodeIssuedAtTime(db))

	u.EmailConfirmedAt, u.EncryptedPassword, u.InvitedAt = nil, nil, &now
	u.ConfirmationToken, u.ConfirmationSentAt = emailedToken, &now
	u.RecoveryToken, u.RecoverySentAt = emailedToken, &now
	require.NoError(r.t, db.UpdateOnly(u, "email_confirmed_at", "encrypted_password", "invited_at",
		"confirmation_token", "confirmation_sent_at", "recovery_token", "recovery_sent_at"))
	require.NoError(r.t, models.CreateOneTimeToken(db, u.ID, u.GetEmail(), emailedToken, tokenType))
	return r.reload(u)
}

// whileRedeemed sends a request while a row of this table that belongs to u is held, and then takes
// u, as redeeming a code does. Both must finish.
func (r *sessionRig) whileRedeemed(table string, u *models.User, request func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	r.t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	require.NoError(r.t, r.api.db.Transaction(func(tx *storage.Connection) error {
		if err := tx.RawQuery("SELECT id FROM "+table+" WHERE user_id = ? FOR UPDATE", u.ID).Exec(); err != nil {
			return err
		}
		go func() { done <- request() }()
		r.awaitLockWaiter()
		_, err := models.LockUserAgainstChange(tx, u.ID)
		return err
	}))
	return <-done
}

// Proving the email of an account ends the codes given out before, so it holds those before the user.
func TestVerificationDuringACodeRedemption(t *testing.T) {
	types := map[string]models.OneTimeTokenType{"recovery": models.RecoveryToken, "invite": models.ConfirmationToken}
	for verification, tokenType := range types {
		for _, table := range []string{"flow_state", "oauth_authorizations"} {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				t.Run(verification+" "+table+" "+method, func(t *testing.T) {
					r, client := clientRig(t)
					u := r.codeHolder(client, tokenType)
					w := r.whileRedeemed(table, u, func() *httptest.ResponseRecorder {
						if method == http.MethodGet {
							return r.do(method, "/verify?type="+verification+"&token="+emailedToken, "", nil)
						}
						return r.do(method, "/verify", "", map[string]any{"type": verification, "token_hash": emailedToken})
					})
					if method == http.MethodGet {
						require.NotEmpty(t, r.redirectParams(w).Get("access_token"), w.Header().Get("Location"))
					} else {
						require.Equal(t, http.StatusOK, w.Code, w.Body.String())
					}
					require.True(t, r.reload(u).IsConfirmed())
					left, err := r.api.db.Where("user_id = ?", u.ID).Count(&models.FlowState{})
					require.NoError(t, err)
					require.Zero(t, left)
				})
			}
		}
	}
}

// Deleting a user deletes their authorizations, answered or not, so it holds those before the user.
func TestUserDeletedDuringACodeRedemption(t *testing.T) {
	r, client := clientRig(t)
	u := r.user("holder@example.com")
	r.clientCode(client, u)
	w := r.whileRedeemed("oauth_authorizations", u, func() *httptest.ResponseRecorder {
		return r.do(http.MethodDelete, "/admin/users/"+u.ID.String(), r.serviceRole(), nil)
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	_, err := models.FindUserByID(r.api.db, u.ID)
	require.True(t, models.IsNotFoundError(err))
}
