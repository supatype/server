package tokenaud

import (
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/jwtsecret"
)

func TestSignedWithAcceptsThePreviousSecretOnlyInsideTheWindow(t *testing.T) {
	expiry := time.Unix(2_000_000_000, 0)
	old, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "u"}).SignedString([]byte("old-secret"))
	require.NoError(t, err)
	at := func(now time.Time) jwtsecret.Set {
		return jwtsecret.New("new-secret", jwtsecret.FormatPrevious("old-secret", expiry), func() time.Time { return now })
	}
	require.True(t, SignedWith(old, at(expiry.Add(-time.Second))))
	require.False(t, SignedWith(old, at(expiry)))
}
