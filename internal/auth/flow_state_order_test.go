package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
)

// A link opened while a code of the same user is redeemed waits its turn, and both finish.
func TestLinkOpenedWhileACodeIsRedeemed(t *testing.T) {
	r := newMailRig(t)
	u := r.user("order@example.com")
	r.recoveryCode(u)
	flowState, err := models.FindFlowStateByUserID(r.api.db, u.ID.String(), models.Recovery)
	require.NoError(t, err)
	now := time.Now()
	u = r.reload(u)
	u.RecoveryToken, u.RecoverySentAt = PKCEPrefix+"second", &now
	require.NoError(t, r.api.db.UpdateOnly(u, "recovery_token", "recovery_sent_at"))
	require.NoError(t, models.CreateOneTimeToken(r.api.db, u.ID, u.GetEmail(), u.RecoveryToken, models.RecoveryToken))

	done := make(chan url.Values, 1)
	require.NoError(t, r.api.db.Transaction(func(tx *storage.Connection) error {
		if _, err := models.LockFlowState(tx, flowState.ID); err != nil {
			return err
		}
		go func() {
			done <- r.redirectParams(r.do(http.MethodGet, "/verify?type=recovery&token="+PKCEPrefix+"second", "", nil))
		}()
		r.awaitLockWaiter()
		_, err := r.api.issueRefreshToken(httptest.NewRequest(http.MethodPost, "/token", nil), http.Header{}, tx, r.reload(u), models.Recovery, models.GrantParams{})
		return err
	}))
	params := <-done
	require.NotEmpty(t, params.Get("code"), "%v", params)
}

// A link whose sign-in is no longer known says so, and is not used up.
func TestLinkWithoutItsFlowState(t *testing.T) {
	r := newMailRig(t)
	u := r.user("order@example.com")
	link := r.recoveryLink(u)
	require.NoError(t, r.api.db.RawQuery("DELETE FROM flow_state WHERE user_id = ?", u.ID).Exec())
	params := r.redirectParams(r.do(http.MethodGet, link, "", nil))
	require.Equal(t, "flow_state_not_found", params.Get("error_code"), "%v", params)
	require.NotEmpty(t, r.reload(u).RecoveryToken)
}
