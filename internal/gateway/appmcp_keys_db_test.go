package gateway

import (
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
)

// The key store reads and updates the auth database in one statement, so this runs only where the
// auth test database is configured (hack/test.env), as in CI, and skips elsewhere.
func TestDBMCPKeyStoreUsesALiveKeyAndRefusesTheRest(t *testing.T) {
	requireAuthEnvironment(t)
	cfg, err := conf.LoadGlobalKeepingEnv(authTestConfig)
	require.NoError(t, err)
	db, err := storage.DialContext(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	user, err := models.NewUser("", uuid.Must(uuid.NewV4()).String()+"@mcpkeys.example", "secret", cfg.JWT.Aud, nil)
	require.NoError(t, err)
	require.NoError(t, db.Create(user))
	t.Cleanup(func() {
		_ = db.RawQuery("delete from "+(&models.MCPAPIKey{}).TableName()+" where user_id = ?", user.ID).Exec()
		_ = db.Destroy(user)
	})

	newKey := func() (string, *models.MCPAPIKey) {
		raw, hash, err := models.GenerateMCPAPIKey()
		require.NoError(t, err)
		key := models.NewMCPAPIKey(user.ID, "ci", []string{"mcp:read", "mcp:write"}, hash)
		require.NoError(t, models.CreateMCPAPIKey(db, key))
		return raw, key
	}
	store := DBMCPKeyStore{DB: db}
	at := time.Now().UTC().Truncate(time.Second)

	raw, stored := newKey()
	got, err := store.UseKey(t.Context(), hashMCPKey(raw), at)
	require.NoError(t, err)
	require.Equal(t, stored.ID.String(), got.ID)
	require.Equal(t, user.ID.String(), got.UserID)
	require.ElementsMatch(t, []string{"mcp:read", "mcp:write"}, got.Scopes)
	require.Equal(t, user.GetEmail(), got.Email)

	_, err = store.UseKey(t.Context(), hashMCPKey("stmcp_"+"unknownunknownunknownunknownunknownunknown"), at)
	require.ErrorIs(t, err, ErrMCPKeyNotFound)

	revoked, revokedKey := newKey()
	ok, err := models.RevokeMCPAPIKey(db, user.ID, revokedKey.ID)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = store.UseKey(t.Context(), hashMCPKey(revoked), at)
	require.ErrorIs(t, err, ErrMCPKeyNotFound, "a revoked key is refused like an unknown one")

	banned, _ := newKey()
	until := at.Add(time.Hour)
	user.BannedUntil = &until
	require.NoError(t, db.UpdateOnly(user, "banned_until"))
	_, err = store.UseKey(t.Context(), hashMCPKey(banned), at)
	require.ErrorIs(t, err, ErrMCPKeyNotFound, "a key of a banned user is refused")
}
