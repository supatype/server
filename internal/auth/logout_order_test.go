package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
)

// Signing out while a session is raised to the second factor waits for that to finish, and both do.
// Each touches several sessions of the user, so each holds the user before any of them.
func TestSignOutWhileASessionIsRaised(t *testing.T) {
	for scope, left := range map[string]int{"global": 0, "others": 1} {
		t.Run(scope, func(t *testing.T) {
			r := newSessionRig(t, nil)
			u := r.user("raised@example.com")
			signIn := func() (*AccessTokenResponse, *models.Session) {
				return r.signIn(u, models.PasswordGrant, models.GrantParams{})
			}
			signIn()
			_, raised := signIn() // between two others, so a sign-out reaches one of them first
			signIn()
			caller, own := signIn()

			done := make(chan *httptest.ResponseRecorder, 1)
			require.NoError(t, r.api.db.Transaction(func(tx *storage.Connection) error {
				if _, err := models.LockUserAgainstChange(tx, u.ID); err != nil {
					return err
				}
				if err := models.LockSession(tx, raised.ID); err != nil {
					return err
				}
				go func() { done <- r.do(http.MethodPost, "/logout?scope="+scope, caller.Token, nil) }()
				r.awaitLockWaiter()
				if err := raised.UpdateAALAndAssociatedFactor(tx, models.AAL2, nil); err != nil {
					return err
				}
				return tx.RawQuery("DELETE FROM sessions WHERE user_id = ? AND id NOT IN (?, ?)", u.ID, raised.ID, own.ID).Exec()
			}))
			w := <-done
			require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
			sessions, err := models.FindAllSessionsForUser(r.api.db, u.ID, false)
			require.NoError(t, err)
			require.Len(t, sessions, left)
		})
	}
}
