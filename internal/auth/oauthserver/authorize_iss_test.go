package oauthserver

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage/test"
	"github.com/supatype/server/internal/auth/tokens"
	"github.com/supatype/server/internal/cimd"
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
	q := queryOf(t, buildErrorRedirectURL("https://client.example/cb", "access_denied", "no", "s1", "https://api.example.com/auth/v1"))
	require.Equal(t, "https://api.example.com/auth/v1", q.Get("iss"))
	require.Equal(t, "access_denied", q.Get("error"))
	require.Equal(t, "s1", q.Get("state"))
}

// With no issuer configured there is nothing true to say, so no empty iss is sent.
func TestRFC9207NoIssuerNoParameter(t *testing.T) {
	q := queryOf(t, buildErrorRedirectURL("https://client.example/cb", "server_error", "x", "", ""))
	require.False(t, q.Has("iss"))
}

// RFC 9207 clients compare iss with the metadata issuer byte for byte. Both carry the configured
// issuer as written, trailing slash included, so this pins the redirect half of that pair.
func TestRFC9207IssuerIsTheConfiguredIssuerAsWritten(t *testing.T) {
	const issuer = "https://api.example.com/auth/v1/"
	q := queryOf(t, buildErrorRedirectURL("https://client.example/cb", "access_denied", "no", "", issuer))
	require.Equal(t, issuer, q.Get("iss"))
}

// The consent that ends an authorization can come from another host, so the redirect names the issuer
// the client asked at, which the authorization carries.
func TestRFC9207SuccessRedirectCarriesTheIssuerAskedAt(t *testing.T) {
	custom := "https://app.acme.test/auth/v1"
	authz := &models.OAuthServerAuthorization{RedirectURI: "https://client.example/cb", Issuer: &custom}
	q := queryOf(t, issServer("https://api.example.com/auth/v1").buildSuccessRedirectURL(authz))
	require.Equal(t, custom, q.Get("iss"))
}

func TestAuthorizeRemembersTheCustomDomainItWasAskedOn(t *testing.T) {
	cfg, err := conf.LoadGlobalKeepingEnv(oauthServerTestConfig)
	require.NoError(t, err)
	conn, err := test.SetupDBConnection(cfg)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, models.TruncateAll(conn))

	const custom = "https://app.acme.test"
	cfg.API.ExternalURL = "https://api.example.com"
	cfg.JWT.Issuer = "https://api.example.com/auth/v1"
	cfg.OAuthServer.Enabled = true
	cfg.OAuthServer.AuthorizationPath = "https://api.example.com/studio/oauth/consent"
	cfg.OAuthServer.AllowedResources = []string{appResource, custom + "/mcp/v1"}
	server := NewServer(cfg, conn, tokens.NewService(cfg, &v0hooks.Manager{}))
	server.metadata = cimd.NewResolverWith(&fakeMetadataFetcher{doc: goodDocument()})

	for host, want := range map[string]string{"app.acme.test": custom + "/auth/v1", "api.example.com": cfg.JWT.Issuer, "evil.test": cfg.JWT.Issuer} {
		req := authorizeRequest(cimdClientURL, cimdRedirect)
		req.Header.Set("X-Forwarded-Host", host)
		w := httptest.NewRecorder()
		require.NoError(t, server.OAuthServerAuthorize(w, req))
		page, err := url.Parse(w.Header().Get("Location"))
		require.NoError(t, err)
		authz, err := models.FindOAuthServerAuthorizationByID(conn, page.Query().Get("authorization_id"))
		require.NoError(t, err, w.Header().Get("Location"))
		require.Equal(t, want, server.issuerOf(authz), host)

		// An error goes straight back to the client, naming the same issuer.
		bad := authorizeRequest(cimdClientURL, cimdRedirect)
		bad.URL.RawQuery = strings.Replace(bad.URL.RawQuery, "response_type=code", "response_type=token", 1)
		bad.Header.Set("X-Forwarded-Host", host)
		w = httptest.NewRecorder()
		require.NoError(t, server.OAuthServerAuthorize(w, bad))
		require.Equal(t, want, queryOf(t, w.Header().Get("Location")).Get("iss"), host)
	}
}
