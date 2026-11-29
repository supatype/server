package conf

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/stretchr/testify/require"
)

func TestKeyFuncPicksTheKeyForTheTokenHeader(t *testing.T) {
	cfg := &JWTConfiguration{Secret: "shared-secret", KeyID: "current", Keys: JwtKeysDecoder{}}
	keyFunc := cfg.KeyFunc()
	tokenWith := func(header map[string]any) *jwt.Token { return &jwt.Token{Header: header} }

	t.Run("a kid that names the configured secret", func(t *testing.T) {
		key, err := keyFunc(tokenWith(map[string]any{"kid": "current", "alg": "HS256"}))
		require.NoError(t, err)
		require.Equal(t, []byte("shared-secret"), key)
	})
	t.Run("an HS256 token with an unknown kid falls back to the secret", func(t *testing.T) {
		key, err := keyFunc(tokenWith(map[string]any{"kid": "unknown", "alg": "HS256"}))
		require.NoError(t, err)
		require.Equal(t, []byte("shared-secret"), key)
	})
	t.Run("an HS256 token with a kid that is not a string falls back to the secret", func(t *testing.T) {
		key, err := keyFunc(tokenWith(map[string]any{"kid": 7, "alg": "HS256"}))
		require.NoError(t, err)
		require.Equal(t, []byte("shared-secret"), key)
	})
	t.Run("an HS256 token with no kid uses the secret", func(t *testing.T) {
		key, err := keyFunc(tokenWith(map[string]any{"alg": "HS256"}))
		require.NoError(t, err)
		require.Equal(t, []byte("shared-secret"), key)
	})
	t.Run("another algorithm with an unknown kid has no key", func(t *testing.T) {
		key, err := keyFunc(tokenWith(map[string]any{"kid": "unknown", "alg": "RS256"}))
		require.Nil(t, key)
		require.ErrorContains(t, err, "unrecognized JWT kid")
	})
	t.Run("a token with no algorithm has no key", func(t *testing.T) {
		key, err := keyFunc(tokenWith(map[string]any{}))
		require.Nil(t, key)
		require.Error(t, err)
	})
	t.Run("a configured key that cannot be read is an error", func(t *testing.T) {
		sentinel := errors.New("sentinel")
		broken := &mockKey{err: sentinel}
		cfg := &JWTConfiguration{Keys: JwtKeysDecoder{"abc": JwkInfo{PublicKey: broken, PrivateKey: broken}}}
		key, err := cfg.KeyFunc()(tokenWith(map[string]any{"kid": "abc", "alg": "ES256"}))
		require.Nil(t, key)
		require.Equal(t, sentinel, err)
	})
	t.Run("a configured key is used for its kid", func(t *testing.T) {
		parsed, err := jwk.ParseKey(mustJSON(t, helpToMap(t, testJwtKey)["3"]))
		require.NoError(t, err)
		cfg := &JWTConfiguration{Keys: JwtKeysDecoder{"abc": JwkInfo{PublicKey: parsed, PrivateKey: parsed}}}
		key, err := cfg.KeyFunc()(tokenWith(map[string]any{"kid": "abc", "alg": "ES256"}))
		require.NoError(t, err)
		require.NotNil(t, key)
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}
