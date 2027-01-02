package auth

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
)

func TestLowAALLimitBoundsTheAccessToken(t *testing.T) {
	limit := 5 * time.Minute
	r := newSessionRig(t, func(c *conf.GlobalConfiguration) {
		c.Sessions.AllowLowAAL = &limit
		c.JWT.Exp = 3600
	})
	u := r.user("low@example.com")
	require.NoError(t, r.api.db.Create(models.NewFactor(u, "totp", models.TOTP, models.FactorStateVerified)))

	first, session := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	for name, token := range map[string]*AccessTokenResponse{"sign in": first, "refresh": decodeToken(t, r.refresh(first.RefreshToken))} {
		require.LessOrEqual(t, token.ExpiresAt, session.CreatedAt.Add(limit).Unix(), name)
		require.LessOrEqual(t, token.ExpiresIn, int(limit.Seconds()), name)
		require.Positive(t, token.ExpiresIn, name)
	}

	plain := r.user("no-factor@example.com")
	token, _ := r.signIn(plain, models.PasswordGrant, models.GrantParams{})
	require.Equal(t, 3600, token.ExpiresIn)
}
