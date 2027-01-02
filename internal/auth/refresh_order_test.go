package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
)

// Refreshes of several sessions of one user take turns on the user, and each gets its answer however
// long the turns before it took.
func TestRefreshesOfOneUserQueue(t *testing.T) {
	const sessions = 4
	r := newSessionRig(t, nil)
	u := r.user("refreshing@example.com")
	var open []string
	for range sessions {
		token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
		open = append(open, token.RefreshToken)
	}
	done := make(chan *httptest.ResponseRecorder, sessions)
	require.NoError(t, r.api.db.Transaction(func(tx *storage.Connection) error {
		if _, err := models.LockUserAgainstChange(tx, u.ID); err != nil {
			return err
		}
		for _, refreshToken := range open {
			go func() { done <- r.refresh(refreshToken) }()
		}
		r.awaitLockWaiters(sessions)
		return nil
	}))
	for range sessions {
		w := <-done
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
}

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
		r.awaitLockWaiter()
		return models.Logout(tx, u.ID)
	}))
	w := <-done
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	sessions, err := models.FindAllSessionsForUser(r.api.db, u.ID, false)
	require.NoError(t, err)
	require.Empty(t, sessions)
}
