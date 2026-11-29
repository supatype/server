package tokens

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
)

func TestAccessTokenLifetimeIsShortForAResourceSession(t *testing.T) {
	jwtCfg := &conf.JWTConfiguration{Exp: 3600, OAuthExp: 600}
	require.Equal(t, 600, AccessTokenLifetime(jwtCfg, strPtr("https://mcp.example.com")))
}

func TestAccessTokenLifetimeKeepsExpForANormalSession(t *testing.T) {
	jwtCfg := &conf.JWTConfiguration{Exp: 3600, OAuthExp: 600}
	require.Equal(t, 3600, AccessTokenLifetime(jwtCfg, nil))
	require.Equal(t, 3600, AccessTokenLifetime(jwtCfg, strPtr("")))
}

func TestAccessTokenLifetimeHonoursAConfiguredOAuthExp(t *testing.T) {
	jwtCfg := &conf.JWTConfiguration{Exp: 3600, OAuthExp: 120}
	require.Equal(t, 120, AccessTokenLifetime(jwtCfg, strPtr("r")))
}

func TestAccessTokenLifetimeDefaultsWhenOAuthExpIsUnset(t *testing.T) {
	jwtCfg := &conf.JWTConfiguration{Exp: 3600}
	require.Equal(t, 600, AccessTokenLifetime(jwtCfg, strPtr("r")))
}
