package trustedtoken

import (
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func TestUnverifiedIssuerReadsIssWithoutCheckingAnything(t *testing.T) {
	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iss": "https://one.example.test/admin"}).
		SignedString([]byte("any-key-0123456789abcdef-0123456789"))
	require.NoError(t, err)
	require.Equal(t, "https://one.example.test/admin", UnverifiedIssuer(raw))
	require.Empty(t, UnverifiedIssuer("not a token"))
	require.Empty(t, UnverifiedIssuer(""))
}
