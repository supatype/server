package oauthserver

import (
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
)

// An authorization code is redeemed only for an account that may sign in now.
func (ts *OAuthClientTestSuite) TestCodeOfAnAccountThatMayNotSignIn() {
	client, _ := ts.createTestOAuthClient()
	now, later := time.Now(), time.Now().Add(time.Hour)
	for email, c := range map[string]struct {
		column string
		value  time.Time
		answer string
	}{
		"deleted@example.com": {"deleted_at", now, "invalid_grant"},
		"banned@example.com":  {"banned_until", later, "access_denied"},
	} {
		user := ts.createTestUser(email)
		authz := ts.pendingFlowAuthorization(user, client, appResource, "mcp:read")
		require.NoError(ts.T(), authz.Approve(ts.DB))
		require.NoError(ts.T(), ts.DB.RawQuery("UPDATE users SET "+c.column+" = ? WHERE id = ?", c.value, user.ID).Exec()) // #nosec G202

		_, err := ts.redeem(client, *authz.AuthorizationCode)
		var refused *apierrors.OAuthError
		require.ErrorAs(ts.T(), err, &refused, email)
		require.Equal(ts.T(), c.answer, refused.Err, email)
	}
}
