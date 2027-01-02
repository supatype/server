package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
)

func TestPasswordSignInDoesNotOutliveAPasswordChange(t *testing.T) {
	for _, encrypt := range []bool{false, true} {
		r := newSessionRig(t, func(c *conf.GlobalConfiguration) { c.External.Email.Enabled = true })
		u := r.user("race@example.com")
		if encrypt {
			// The stored hash is not yet encrypted, so signing in rewrites it.
			r.config.Security.DBEncryption.Encrypt = true
			r.config.Security.DBEncryption.EncryptionKeyID = "key"
			r.config.Security.DBEncryption.EncryptionKey = "pwFoiPyybQMqNmYVN0gUnpbfpGQV2sDv9vp0ZAxi_Y4"
			r.config.Security.DBEncryption.DecryptionKeys = map[string]string{"key": r.config.Security.DBEncryption.EncryptionKey}
		}
		signIn := func(password string) *httptest.ResponseRecorder {
			return r.do(http.MethodPost, "/token?grant_type=password", "", map[string]any{"email": u.GetEmail(), "password": password})
		}

		changed := r.reload(u)
		require.NoError(t, changed.SetPassword(context.Background(), "a different password", false, "", ""))
		done := make(chan *httptest.ResponseRecorder, 1)
		require.NoError(t, r.api.db.Transaction(func(tx *storage.Connection) error {
			if err := changed.UpdatePassword(tx, nil); err != nil {
				return err
			}
			go func() { done <- signIn(sessionRulesPassword) }()
			r.awaitLockWaiter()
			return nil
		}))

		w := <-done
		require.Equal(t, http.StatusBadRequest, w.Code, "encrypt %v: %s", encrypt, w.Body.String())
		require.Equal(t, string(apierrors.ErrorCodeInvalidCredentials), responseErrorCode(w))
		sessions, err := models.FindAllSessionsForUser(r.api.db, u.ID, false)
		require.NoError(t, err)
		require.Empty(t, sessions)
		require.Equal(t, http.StatusOK, signIn("a different password").Code)
	}
}

func (r *sessionRig) awaitLockWaiter() { r.awaitLockWaiters(1) }

// awaitLockWaiters waits until n sessions in this database are blocked on a lock.
func (r *sessionRig) awaitLockWaiters(n int) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var row struct {
			Waiting int `db:"waiting"`
		}
		require.NoError(r.t, r.api.db.RawQuery(`SELECT count(*) AS waiting FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'`).First(&row))
		if row.Waiting >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.t.Errorf("fewer than %d sessions waited on a lock", n)
}
