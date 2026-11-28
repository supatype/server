package sessioncheck

import (
	"context"
	"testing"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage/test"
	"github.com/supatype/server/internal/conf"
)

// The DBStore reads through the auth database, so this runs only where the auth test
// database is configured (hack/test.env), as in CI.
func TestDBStoreReadsSessionsAndUsers(t *testing.T) {
	cfg, err := conf.LoadGlobalKeepingEnv("../../hack/test.env")
	require.NoError(t, err)
	conn, err := test.SetupDBConnection(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	user, err := models.NewUser("", uuid.Must(uuid.NewV4()).String()+"@sessioncheck.example", "secret", cfg.JWT.Aud, nil)
	require.NoError(t, err)
	require.NoError(t, conn.Create(user))
	session, err := models.NewSession(user.ID, nil)
	require.NoError(t, err)
	require.NoError(t, conn.Create(session))
	t.Cleanup(func() {
		_ = conn.Destroy(session)
		_ = conn.Destroy(user)
	})

	store := DBStore{DB: conn}
	ctx := context.Background()

	found, err := store.FindSession(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, session.ID, found.ID)

	_, err = store.FindSession(ctx, uuid.Must(uuid.NewV4()))
	require.True(t, models.IsNotFoundError(err), "a missing session is a not-found error, got %v", err)

	aal, err := store.HighestPossibleAAL(ctx, user.ID)
	require.NoError(t, err)
	require.Equal(t, models.AAL1, aal)

	_, err = store.HighestPossibleAAL(ctx, uuid.Must(uuid.NewV4()))
	require.True(t, models.IsNotFoundError(err), "a missing user is a not-found error, got %v", err)

	// A lookup that fails for another reason is passed on as it is, not read as an ended
	// session: the check answers 503 for it rather than signing the caller out.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = store.FindSession(cancelled, session.ID)
	require.Error(t, err)
	require.False(t, models.IsNotFoundError(err), "a failed lookup is not a missing session, got %v", err)
}
