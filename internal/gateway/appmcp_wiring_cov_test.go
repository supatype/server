package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
)

// A lookup that fails for any reason other than "no such key" is a fault in the store, not a bad
// credential, so it must come back as an error the caller can tell apart from ErrMCPKeyNotFound.
func TestDBMCPKeyStoreReportsADatabaseFaultAsAFault(t *testing.T) {
	requireAuthEnvironment(t)
	cfg, err := conf.LoadGlobalKeepingEnv(authTestConfig)
	require.NoError(t, err)
	db, err := storage.DialContext(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = DBMCPKeyStore{DB: db}.UseKey(ctx, hashMCPKey(uuid.Must(uuid.NewV4()).String()), time.Now().UTC())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrMCPKeyNotFound, "a database fault is not an unknown key")
	require.ErrorContains(t, err, "use MCP API key")
}

// The server hands the consent page the auth service's own captcha settings, read per request. The
// page asks on its own origin, so this goes through New and the assembled mux.
func TestNewServesTheConsentConfigFromTheAuthCaptchaSettings(t *testing.T) {
	requireAuthEnvironment(t)
	t.Setenv("SUPATYPE_SECURITY_CAPTCHA_ENABLED", "true")
	t.Setenv("SUPATYPE_SECURITY_CAPTCHA_PROVIDER", "turnstile")
	t.Setenv("SUPATYPE_SECURITY_CAPTCHA_SECRET", "shh")
	t.Setenv("SUPATYPE_SECURITY_CAPTCHA_SITE_KEY", "0x4AAA-wired")

	ctx, cancel := context.WithCancel(context.Background())
	handler, drain, err := New(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		drain()
	})

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, consentConfigPath, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "0x4AAA-wired")
}
