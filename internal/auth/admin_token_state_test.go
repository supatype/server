package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
)

func TestAdminTokenFollowsItsSessionAndUser(t *testing.T) {
	r := newSessionRig(t, nil)
	admin := func(email string) (*models.User, string, *models.Session) {
		u := r.user(email)
		u.Role = "supatype_admin"
		require.NoError(t, r.api.db.UpdateOnly(u, "role"))
		token, session := r.signIn(u, models.PasswordGrant, models.GrantParams{})
		return u, token.Token, session
	}
	list := func(token string) *httptest.ResponseRecorder { return r.do(http.MethodGet, "/admin/users", token, nil) }

	_, live, _ := admin("live@example.com")
	require.Equal(t, http.StatusOK, list(live).Code)

	_, ended, session := admin("ended@example.com")
	require.NoError(t, models.LogoutSession(r.api.db, session.ID))
	r.requireRefused(list(ended), apierrors.ErrorCodeSessionNotFound, "signed out")
	r.requireRefused(r.do(http.MethodPost, "/invite", ended, map[string]any{"email": "x@example.com"}), apierrors.ErrorCodeSessionNotFound, "signed out invite")

	banned, token, _ := admin("banned@example.com")
	require.NoError(t, banned.Ban(r.api.db, time.Hour))
	r.requireRefused(list(token), apierrors.ErrorCodeUserBanned, "banned")

	_, expired, old := admin("expired@example.com")
	require.NoError(t, r.api.db.RawQuery("UPDATE sessions SET not_after = now() - interval '1 minute' WHERE id = ?", old.ID).Exec())
	r.requireRefused(list(expired), apierrors.ErrorCodeSessionExpired, "expired")

	named := func(sub string) string { return r.sign(jwt.MapClaims{"role": "service_role", "sub": sub}) }
	r.requireRefused(list(named(uuid.Must(uuid.NewV4()).String())), apierrors.ErrorCodeUserNotFound, "no such user")
	r.requireRefused(list(named(banned.ID.String())), apierrors.ErrorCodeUserBanned, "banned, no session")

	// A project key names no session and no user.
	for _, claims := range []jwt.MapClaims{
		{"role": "service_role", "iss": "supatype"},
		{"role": "supatype_admin"},
		{"role": "service_role", "sub": "not-a-user-id"},
	} {
		require.Equal(t, http.StatusOK, list(r.sign(claims)).Code, claims)
	}
}
