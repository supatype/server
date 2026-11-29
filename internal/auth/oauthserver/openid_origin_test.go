package oauthserver

import (
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
)

func sharedSecretJWT(t *testing.T) conf.JWTConfiguration {
	t.Helper()
	cfg := &conf.GlobalConfiguration{}
	cfg.JWT.Secret = "secret"
	require.NoError(t, cfg.ApplyDefaults())
	return cfg.JWT
}

func keyPairJWT(t *testing.T) conf.JWTConfiguration {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	priv, err := jwk.FromRaw(rsaKey)
	require.NoError(t, err)
	require.NoError(t, priv.Set(jwk.AlgorithmKey, jwa.RS256))
	require.NoError(t, priv.Set(jwk.KeyOpsKey, jwk.KeyOperationList{jwk.KeyOpSign, jwk.KeyOpVerify}))
	pub, err := priv.PublicKey()
	require.NoError(t, err)
	return conf.JWTConfiguration{Keys: conf.JwtKeysDecoder{"kid": conf.JwkInfo{PublicKey: pub, PrivateKey: priv}}}
}

func TestCheckOpenIDSigning(t *testing.T) {
	hs := sharedSecretJWT(t)
	rs := keyPairJWT(t)

	require.NoError(t, checkOpenIDSigning("email profile", &hs), "no openid scope is fine on a shared secret")
	require.NoError(t, checkOpenIDSigning("openid email", &rs), "key pair projects can sign ID tokens")

	err := checkOpenIDSigning("email openid", &hs)
	require.Error(t, err)
	var authzErr *authorizeError
	require.True(t, errors.As(err, &authzErr))
	require.Equal(t, "invalid_scope", authzErr.code)
	require.Contains(t, authzErr.message, "shared secret")

	require.Error(t, checkOpenIDSigning("openid", &hs), "openid alone is refused too")
	require.Error(t, checkOpenIDSigning("openid", &conf.JWTConfiguration{}), "no signing key cannot sign an ID token")
}

func TestValidateRemainingAuthorizeParamsOpenID(t *testing.T) {
	challenge := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	hs := sharedSecretJWT(t)

	s := &Server{config: &conf.GlobalConfiguration{JWT: hs}}
	err := s.validateRemainingAuthorizeParams(&AuthorizeParams{Scope: "openid", CodeChallenge: challenge, CodeChallengeMethod: "S256"})
	var authzErr *authorizeError
	require.True(t, errors.As(err, &authzErr))
	require.Equal(t, "invalid_scope", authzErr.code)

	// A default scope that carries openid is checked the same way.
	s.config.OAuthServer.DefaultScope = "openid email"
	err = s.validateRemainingAuthorizeParams(&AuthorizeParams{CodeChallenge: challenge, CodeChallengeMethod: "S256"})
	require.True(t, errors.As(err, &authzErr))
	require.Equal(t, "invalid_scope", authzErr.code)

	s.config.OAuthServer.DefaultScope = "email"
	require.NoError(t, s.validateRemainingAuthorizeParams(&AuthorizeParams{CodeChallenge: challenge, CodeChallengeMethod: "S256"}))
}

func TestAuthorizationRedirectURL(t *testing.T) {
	cases := []struct {
		name string
		site string
		path string
		want string
	}{
		{"relative path joins the site URL", "https://app.example.com/", "/oauth/consent", "https://app.example.com/oauth/consent?authorization_id=abc"},
		{"relative path without a slash", "https://app.example.com", "oauth/consent", "https://app.example.com/oauth/consent?authorization_id=abc"},
		{"absolute URL is used as is", "https://app.example.com", "https://api.example.com/studio/oauth/consent", "https://api.example.com/studio/oauth/consent?authorization_id=abc"},
		{"absolute URL keeps its query", "https://app.example.com", "http://localhost:18474/studio/consent?theme=dark", "http://localhost:18474/studio/consent?authorization_id=abc&theme=dark"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &Server{config: &conf.GlobalConfiguration{SiteURL: c.site}}
			s.config.OAuthServer.AuthorizationPath = c.path
			require.Equal(t, c.want, s.authorizationRedirectURL("abc", ""))
		})
	}
}

func TestValidateRequestOriginAuthorizationPage(t *testing.T) {
	cfg := &conf.GlobalConfiguration{SiteURL: "https://app.example.com"}
	cfg.OAuthServer.AuthorizationPath = "https://api.example.com/studio/oauth/consent"
	s := &Server{config: cfg}

	originCheck := func(origin string) error {
		r := httptest.NewRequest(http.MethodPost, "/oauth/authorizations/x/consent", nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		return s.validateRequestOrigin(r)
	}

	require.NoError(t, originCheck(""), "no Origin is fine")
	require.NoError(t, originCheck("https://app.example.com"), "the site still works")
	require.NoError(t, originCheck("https://api.example.com"), "the authorization page origin is accepted")
	require.Error(t, originCheck("http://api.example.com"), "scheme must match")
	require.Error(t, originCheck("https://api.example.com:8443"), "port must match")
	require.Error(t, originCheck("https://evil.example.com"), "other origins stay refused")
	require.Error(t, originCheck("https://studio.example.com"), "sibling hosts stay refused")

	// A relative path adds nothing.
	cfg.OAuthServer.AuthorizationPath = "/oauth/consent"
	require.Error(t, originCheck("https://api.example.com"))
}
