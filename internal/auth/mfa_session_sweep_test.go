package auth

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
)

func TestMFAEndsWeakerSessionsAndKeepsOAuthClients(t *testing.T) {
	r := newSessionRig(t, func(c *conf.GlobalConfiguration) {
		c.MFA.TOTP.EnrollEnabled, c.MFA.TOTP.VerifyEnabled = true, true
	})
	u := r.user("sweep@example.com")
	_, unrated := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	require.NoError(t, r.api.db.RawQuery("UPDATE sessions SET aal = NULL WHERE id = ?", unrated.ID).Exec())
	_, weak := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	_, client := r.oauthSignIn(u)
	current, own := r.signIn(u, models.PasswordGrant, models.GrantParams{})

	r.verifyTOTP(current.Token)

	kept := func(s *models.Session) bool {
		_, err := models.FindSessionByID(r.api.db, s.ID, false)
		if err != nil {
			require.True(t, models.IsNotFoundError(err), err)
		}
		return err == nil
	}
	require.True(t, kept(own), "the session that verified")
	require.False(t, kept(weak), "an AAL1 session")
	require.False(t, kept(unrated), "a session with no level")
	require.True(t, kept(client), "an OAuth client's session")
}
