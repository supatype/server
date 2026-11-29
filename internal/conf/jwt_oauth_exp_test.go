package conf

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOAuthAccessTokenLifetimeDefaultsToTenMinutes(t *testing.T) {
	setMinimalEnv(t)
	t.Setenv("SUPATYPE_JWT_OAUTH_EXP", "")

	cfg, err := LoadGlobalFromEnv()
	require.NoError(t, err)
	require.Equal(t, 600, cfg.JWT.OAuthExp)
	require.Equal(t, 3600, cfg.JWT.Exp, "normal sessions keep JWT.Exp")
}

func TestOAuthAccessTokenLifetimeIsConfigurable(t *testing.T) {
	setMinimalEnv(t)
	t.Setenv("SUPATYPE_JWT_OAUTH_EXP", "300")

	cfg, err := LoadGlobalFromEnv()
	require.NoError(t, err)
	require.Equal(t, 300, cfg.JWT.OAuthExp)
}
