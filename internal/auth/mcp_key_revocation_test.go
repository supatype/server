package auth

import (
	"testing"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
)

// These tests need the auth database, as every test built on setupAPIForTest does, and truncate it.

func TestSessionEndingEventsRevokeTheUsersMCPKeys(t *testing.T) {
	api, config, err := setupAPIForTest()
	require.NoError(t, err)
	defer api.db.Close()

	newUserWithKey := func() (*models.User, *models.MCPAPIKey) {
		models.TruncateAll(api.db)
		u, err := models.NewUser("", "keys@example.com", "password", config.JWT.Aud, nil)
		require.NoError(t, err)
		require.NoError(t, api.db.Create(u))
		_, hash, err := models.GenerateMCPAPIKey()
		require.NoError(t, err)
		key := models.NewMCPAPIKey(u.ID, "ci", []string{"mcp:read"}, hash)
		require.NoError(t, models.CreateMCPAPIKey(api.db, key))
		return u, key
	}
	active := func(u *models.User) int {
		n, err := models.CountActiveMCPAPIKeysByUser(api.db, u.ID)
		require.NoError(t, err)
		return n
	}

	events := map[string]func(*models.User) error{
		"a global sign-out": func(u *models.User) error { return models.Logout(api.db, u.ID) },
		"a password change from one session": func(u *models.User) error {
			s, err := models.NewSession(u.ID, nil)
			require.NoError(t, err)
			require.NoError(t, api.db.Create(s))
			return api.db.Transaction(func(tx *storage.Connection) error { return u.UpdatePassword(tx, &s.ID) })
		},
		"a password reset with no session": func(u *models.User) error {
			return api.db.Transaction(func(tx *storage.Connection) error { return u.UpdatePassword(tx, nil) })
		},
		"revoking every key": func(u *models.User) error { return models.RevokeAllMCPAPIKeys(api.db, u.ID) },
	}
	for name, event := range events {
		u, _ := newUserWithKey()
		require.Equal(t, 1, active(u), name)
		require.NoError(t, event(u), name)
		require.Equal(t, 0, active(u), name+" must revoke the key")
	}

	// A local sign-out of one session ends no key.
	u, _ := newUserWithKey()
	s, err := models.NewSession(u.ID, nil)
	require.NoError(t, err)
	require.NoError(t, api.db.Create(s))
	require.NoError(t, models.LogoutSession(api.db, s.ID))
	require.Equal(t, 1, active(u))

	// Another user's keys are untouched.
	other := uuid.Must(uuid.NewV4())
	require.NoError(t, models.RevokeAllMCPAPIKeys(api.db, other))
	require.Equal(t, 1, active(u))
}
