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

// A refresh that starts while the user's sessions are being ended leaves the session free until the
// user is, so both finish: the sessions end and the refresh is refused.
func TestRefreshWhileSessionsEnd(t *testing.T) {
	r := newSessionRig(t, nil)
	u := r.user("refreshing@example.com")
	open, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})

	done := make(chan *httptest.ResponseRecorder, 1)
	require.NoError(t, r.api.db.Transaction(func(tx *storage.Connection) error {
		if _, err := models.LockUserAgainstChange(tx, u.ID); err != nil {
			return err
		}
		go func() { done <- r.refresh(open.RefreshToken) }()
		// The refresh asks again rather than wait in the database, so there is no waiter to look for.
		time.Sleep(500 * time.Millisecond)
		return models.Logout(tx, u.ID)
	}))
	w := <-done
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	sessions, err := models.FindAllSessionsForUser(r.api.db, u.ID, false)
	require.NoError(t, err)
	require.Empty(t, sessions)
}
