package conf

import (
	"crypto/rand"
	"crypto/rsa"
	"testing"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/stretchr/testify/require"
)

func TestApplyDefaultsJWTIssuer(t *testing.T) {
	cases := []struct {
		name        string
		issuer      string
		externalURL string
		want        string
	}{
		{"unset takes the external URL plus auth/v1", "", "http://localhost:18474", "http://localhost:18474/auth/v1"},
		{"trailing slash is trimmed", "", "https://api.example.com/", "https://api.example.com/auth/v1"},
		{"several trailing slashes are trimmed", "", "https://api.example.com///", "https://api.example.com/auth/v1"},
		{"an explicit issuer wins", "https://issuer.example.com", "http://localhost:18474", "https://issuer.example.com"},
		{"no external URL leaves it empty", "", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &GlobalConfiguration{}
			cfg.JWT.Secret = "secret"
			cfg.JWT.Issuer = c.issuer
			cfg.API.ExternalURL = c.externalURL
			require.NoError(t, cfg.ApplyDefaults())
			require.Equal(t, c.want, cfg.JWT.Issuer)
		})
	}
}

func TestSignsWithSharedSecret(t *testing.T) {
	hs := &GlobalConfiguration{}
	hs.JWT.Secret = "secret"
	require.NoError(t, hs.ApplyDefaults())
	shared, err := SignsWithSharedSecret(&hs.JWT)
	require.NoError(t, err)
	require.True(t, shared, "the default shared secret is HS256")

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	priv, err := jwk.FromRaw(rsaKey)
	require.NoError(t, err)
	require.NoError(t, priv.Set(jwk.AlgorithmKey, jwa.RS256))
	require.NoError(t, priv.Set(jwk.KeyOpsKey, jwk.KeyOperationList{jwk.KeyOpSign, jwk.KeyOpVerify}))
	pub, err := priv.PublicKey()
	require.NoError(t, err)
	asym := JWTConfiguration{Keys: JwtKeysDecoder{"kid": JwkInfo{PublicKey: pub, PrivateKey: priv}}}
	shared, err = SignsWithSharedSecret(&asym)
	require.NoError(t, err)
	require.False(t, shared, "an RS256 key pair is not a shared secret")

	_, err = SignsWithSharedSecret(&JWTConfiguration{})
	require.Error(t, err, "no signing key is an error, not a silent answer")
}
