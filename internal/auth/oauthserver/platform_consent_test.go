package oauthserver

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
)

const platformToken = "tenant-alpha-consent-token"

func platformServer(token string) *Server {
	cfg := &conf.GlobalConfiguration{}
	cfg.OAuthServer.PlatformConsentToken = token
	return &Server{config: cfg}
}

func statusOf(t *testing.T, err error) int {
	t.Helper()
	var httpErr *apierrors.HTTPError
	require.True(t, errors.As(err, &httpErr), "want an HTTPError, got %v", err)
	return httpErr.HTTPStatus
}

func TestPlatformConsentEnabledOnlyWhenConfigured(t *testing.T) {
	require.False(t, platformServer("").PlatformConsentEnabled())
	require.False(t, platformServer("   ").PlatformConsentEnabled())
	require.True(t, platformServer(platformToken).PlatformConsentEnabled())
}

func TestPlatformConsentTokenGuard(t *testing.T) {
	cases := []struct {
		name, configured, header string
		ok                       bool
	}{
		{"right token", platformToken, "Bearer " + platformToken, true},
		{"wrong token", platformToken, "Bearer another-tenants-token", false},
		{"token with a suffix", platformToken, "Bearer " + platformToken + "x", false},
		{"no bearer prefix", platformToken, platformToken, false},
		{"no header", platformToken, "", false},
		{"empty bearer", platformToken, "Bearer ", false},
		{"unconfigured refuses an empty bearer", "", "Bearer ", false},
		{"unconfigured refuses everything", "", "Bearer " + platformToken, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.ok, platformTokenMatches(tc.configured, tc.header))
			r := httptest.NewRequest(http.MethodGet, "/oauth/platform/authorizations/x", nil)
			if tc.header != "" {
				r.Header.Set("Authorization", tc.header)
			}
			_, err := platformServer(tc.configured).RequirePlatformConsentToken(httptest.NewRecorder(), r)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.Equal(t, http.StatusUnauthorized, statusOf(t, err))
		})
	}
}

func pendingAuthorization(now time.Time) *models.OAuthServerAuthorization {
	return &models.OAuthServerAuthorization{
		AuthorizationID: "authz",
		Status:          models.OAuthServerAuthorizationPending,
		CreatedAt:       now.Add(-time.Minute),
		ExpiresAt:       now.Add(9 * time.Minute),
	}
}

func TestCheckPlatformAuthorization(t *testing.T) {
	now := time.Now()
	user := uuid.Must(uuid.NewV4())
	other := uuid.Must(uuid.NewV4())

	require.Equal(t, http.StatusNotFound, statusOf(t, checkPlatformAuthorization(nil, user, now)), "unknown authorization")

	expired := pendingAuthorization(now)
	expired.ExpiresAt = now.Add(-time.Second)
	err := checkPlatformAuthorization(expired, user, now)
	require.Equal(t, http.StatusNotFound, statusOf(t, err))
	require.True(t, isExpiredRefusal(err), "an expired one is reported so it can be marked")

	for _, status := range []models.OAuthServerAuthorizationStatus{
		models.OAuthServerAuthorizationApproved, // single use
		models.OAuthServerAuthorizationDenied,   // deny is final
		models.OAuthServerAuthorizationExpired,
	} {
		used := pendingAuthorization(now)
		used.Status = status
		require.Equal(t, http.StatusBadRequest, statusOf(t, checkPlatformAuthorization(used, user, now)), string(status))
	}

	bound := pendingAuthorization(now)
	bound.UserID = &other
	require.Equal(t, http.StatusNotFound, statusOf(t, checkPlatformAuthorization(bound, user, now)), "bound to another user")

	bound.UserID = &user
	require.NoError(t, checkPlatformAuthorization(bound, user, now), "bound to this user")
	require.NoError(t, checkPlatformAuthorization(pendingAuthorization(now), user, now), "not yet bound")
}

func TestCheckPlatformUser(t *testing.T) {
	now := time.Now()
	later := now.Add(time.Hour)
	usable := func() *models.User {
		return &models.User{ID: uuid.Must(uuid.NewV4()), EmailConfirmedAt: &now}
	}

	require.NoError(t, checkPlatformUser(usable()))
	require.Equal(t, http.StatusBadRequest, statusOf(t, checkPlatformUser(nil)), "no such user")

	deleted := usable()
	deleted.DeletedAt = &now
	require.Equal(t, http.StatusBadRequest, statusOf(t, checkPlatformUser(deleted)))

	banned := usable()
	banned.BannedUntil = &later
	require.Equal(t, http.StatusBadRequest, statusOf(t, checkPlatformUser(banned)))

	anonymous := usable()
	anonymous.IsAnonymous = true
	require.Equal(t, http.StatusBadRequest, statusOf(t, checkPlatformUser(anonymous)))

	unconfirmed := usable()
	unconfirmed.EmailConfirmedAt = nil
	require.Equal(t, http.StatusBadRequest, statusOf(t, checkPlatformUser(unconfirmed)))
}

func TestParsePlatformDecision(t *testing.T) {
	id := uuid.Must(uuid.NewV4())

	got, err := parsePlatformDecision([]byte(`{"user_id":"` + id.String() + `","action":"approve"}`))
	require.NoError(t, err)
	require.Equal(t, platformDecision{UserID: id, Action: OAuthServerConsentActionApprove}, got)

	got, err = parsePlatformDecision([]byte(`{"user_id":"` + id.String() + `","action":"deny"}`))
	require.NoError(t, err)
	require.Equal(t, OAuthServerConsentActionDeny, got.Action)

	for name, body := range map[string]string{
		"not json":       `nope`,
		"no user":        `{"action":"approve"}`,
		"nil user":       `{"user_id":"00000000-0000-0000-0000-000000000000","action":"approve"}`,
		"bad user":       `{"user_id":"not-a-uuid","action":"approve"}`,
		"no action":      `{"user_id":"` + id.String() + `"}`,
		"unknown action": `{"user_id":"` + id.String() + `","action":"allow"}`,
	} {
		_, err := parsePlatformDecision([]byte(body))
		require.Error(t, err, name)
		require.Equal(t, http.StatusBadRequest, statusOf(t, err), name)
	}
}
