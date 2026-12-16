package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"testing"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
)

func TestBuildOpenIDConfiguration(t *testing.T) {
	hs := &conf.GlobalConfiguration{}
	hs.JWT.Secret = "secret"
	hs.API.ExternalURL = "http://localhost:18474"
	require.NoError(t, hs.ApplyDefaults())

	got := buildOpenIDConfiguration(hs)
	require.Equal(t, "http://localhost:18474/auth/v1", got.Issuer)
	require.Equal(t, "http://localhost:18474/auth/v1/oauth/token", got.TokenEndpoint)
	require.NotContains(t, got.ScopesSupported, models.ScopeOpenID, "a shared secret cannot sign ID tokens")
	require.Contains(t, got.ScopesSupported, models.ScopeEmail)
	require.Empty(t, got.IDTokenSigningAlgValuesSupported)
	body, err := json.Marshal(got)
	require.NoError(t, err)
	require.Contains(t, string(body), `"id_token_signing_alg_values_supported":[]`,
		"OIDC Discovery requires the field, and MCP clients reject the document without it")
	require.Contains(t, models.SupportedOAuthScopes, models.ScopeOpenID, "the shared list is not mutated")

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	priv, err := jwk.FromRaw(rsaKey)
	require.NoError(t, err)
	require.NoError(t, priv.Set(jwk.AlgorithmKey, jwa.RS256))
	require.NoError(t, priv.Set(jwk.KeyOpsKey, jwk.KeyOperationList{jwk.KeyOpSign, jwk.KeyOpVerify}))
	pub, err := priv.PublicKey()
	require.NoError(t, err)
	rs := &conf.GlobalConfiguration{}
	rs.JWT.Keys = conf.JwtKeysDecoder{"kid": conf.JwkInfo{PublicKey: pub, PrivateKey: priv}}
	rs.JWT.Issuer = "https://issuer.example.com/"

	got = buildOpenIDConfiguration(rs)
	require.Contains(t, got.ScopesSupported, models.ScopeOpenID)
	require.Equal(t, []string{"RS256", "HS256", "ES256"}, got.IDTokenSigningAlgValuesSupported)
	require.Equal(t, "https://issuer.example.com/oauth/authorize", got.AuthorizationEndpoint)
}

func TestDiscoveryAdvertisesMCPScopes(t *testing.T) {
	for _, canSign := range []bool{true, false} {
		got := discoveryScopes(canSign)
		require.Contains(t, got, models.ScopeMCPRead)
		require.Contains(t, got, models.ScopeMCPWrite)
		require.Contains(t, got, models.ScopeMCPDeploy)
	}
	require.NotContains(t, models.SupportedOAuthScopes, models.ScopeMCPRead, "the shared list is not mutated")
	require.NotContains(t, models.SupportedOAuthScopes, models.ScopeMCPDeploy, "the shared list is not mutated")
}

func TestDiscoveryDoesNotAdvertiseClientIDMetadataDocuments(t *testing.T) {
	cfg := &conf.GlobalConfiguration{}
	cfg.JWT.Secret = "secret"
	cfg.API.ExternalURL = "http://localhost:18474"
	require.NoError(t, cfg.ApplyDefaults())

	body, err := json.Marshal(buildOpenIDConfiguration(cfg))
	require.NoError(t, err)
	require.Contains(t, string(body), `"client_id_metadata_document_supported":false`)
}

// RFC 9207: the metadata says the authorization response carries iss, so a client knows to check it.
func TestDiscoveryAdvertisesAuthorizationResponseIss(t *testing.T) {
	cfg := &conf.GlobalConfiguration{}
	cfg.JWT.Secret = "secret"
	cfg.API.ExternalURL = "http://localhost:18474"
	require.NoError(t, cfg.ApplyDefaults())

	body, err := json.Marshal(buildOpenIDConfiguration(cfg))
	require.NoError(t, err)
	require.Contains(t, string(body), `"authorization_response_iss_parameter_supported":true`)
}

// The metadata issuer is the configured issuer as written, which is also what the authorization
// response sends as iss (RFC 9207) and what tokens carry. Trimming one of the three would break the
// byte for byte match clients make.
func TestDiscoveryIssuerIsTheConfiguredIssuerAsWritten(t *testing.T) {
	cfg := &conf.GlobalConfiguration{}
	cfg.JWT.Secret = "secret"
	cfg.JWT.Issuer = "https://api.example.com/auth/v1/"
	cfg.API.ExternalURL = "https://api.example.com"

	require.Equal(t, cfg.JWT.Issuer, buildOpenIDConfiguration(cfg).Issuer)
}
