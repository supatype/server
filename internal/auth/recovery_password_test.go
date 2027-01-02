package auth

import (
	"net/http"
	"testing"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
)

func TestRecoverySessionSetsAPasswordWithoutTheOldOne(t *testing.T) {
	r := newSessionRig(t, func(c *conf.GlobalConfiguration) {
		c.Security.UpdatePasswordRequireCurrentPassword = true
		c.Security.UpdatePasswordRequireReauthentication = false
	})
	change := map[string]any{"password": "a brand new password"}
	for _, method := range []models.AuthenticationMethod{models.Recovery, models.OTP, models.MagicLink} {
		u := r.user(uuid.Must(uuid.NewV4()).String() + "@example.com")
		token, _ := r.signIn(u, method, models.GrantParams{})
		w := r.do(http.MethodPut, "/user", token.Token, change)
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", method, w.Body.String())
	}
	u := r.user("ordinary@example.com")
	token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	w := r.do(http.MethodPut, "/user", token.Token, change)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Equal(t, string(apierrors.ErrorCodeCurrentPasswordRequired), responseErrorCode(w))
}
