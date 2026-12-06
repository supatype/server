package oauthserver

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
)

// issServer is a Server that needs no database: the redirect builders read only the configuration.
func issServer(issuer string) *Server {
	cfg := &conf.GlobalConfiguration{}
	cfg.JWT.Issuer = issuer
	return &Server{config: cfg}
}

func queryOf(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u.Query()
}

// RFC 9207: the redirect back to the client names the issuer that produced it, so a client that
// talks to several issuers can tell a mixed-up response from a real one.
func TestRFC9207SuccessRedirectCarriesIssuer(t *testing.T) {
	code, state := "the-code", "the-state"
	authz := &models.OAuthServerAuthorization{
		RedirectURI: "https://client.example/cb?keep=1", AuthorizationCode: &code, State: &state,
	}
	q := queryOf(t, issServer("https://api.example.com/auth/v1").buildSuccessRedirectURL(authz))
	require.Equal(t, "https://api.example.com/auth/v1", q.Get("iss"))
	require.Equal(t, code, q.Get("code"))
	require.Equal(t, state, q.Get("state"))
	require.Equal(t, "1", q.Get("keep"), "the client's own query survives")
}

func TestRFC9207ErrorRedirectCarriesIssuer(t *testing.T) {
	q := queryOf(t, issServer("https://api.example.com/auth/v1").
		buildErrorRedirectURL("https://client.example/cb", "access_denied", "no", "s1"))
	require.Equal(t, "https://api.example.com/auth/v1", q.Get("iss"))
	require.Equal(t, "access_denied", q.Get("error"))
	require.Equal(t, "s1", q.Get("state"))
}

// With no issuer configured there is nothing true to say, so no empty iss is sent.
func TestRFC9207NoIssuerNoParameter(t *testing.T) {
	q := queryOf(t, issServer("").buildErrorRedirectURL("https://client.example/cb", "server_error", "x", ""))
	require.False(t, q.Has("iss"))
}

// RFC 9207 clients compare iss with the metadata issuer byte for byte. Both carry the configured
// issuer as written, trailing slash included, so this pins the redirect half of that pair.
func TestRFC9207IssuerIsTheConfiguredIssuerAsWritten(t *testing.T) {
	const issuer = "https://api.example.com/auth/v1/"
	q := queryOf(t, issServer(issuer).buildErrorRedirectURL("https://client.example/cb", "access_denied", "no", ""))
	require.Equal(t, issuer, q.Get("iss"))
}
