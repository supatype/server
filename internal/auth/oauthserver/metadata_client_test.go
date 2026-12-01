package oauthserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage/test"
	"github.com/supatype/server/internal/auth/tokens"
	"github.com/supatype/server/internal/cimd"
	"github.com/supatype/server/internal/conf"
)

const (
	cimdClientURL = "https://client.example.com/oauth/client.json"
	cimdRedirect  = "https://client.example.com/callback"
	pkceChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
)

// fakeMetadataFetcher answers every fetch with doc, or err when it is set.
type fakeMetadataFetcher struct {
	doc   *cimd.Document
	err   error
	calls int
}

func (f *fakeMetadataFetcher) Fetch(_ context.Context, u string) (*cimd.Result, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	doc := *f.doc
	doc.ClientID = u
	return &cimd.Result{Document: &doc, TTL: time.Hour}, nil
}

func goodDocument() *cimd.Document {
	return &cimd.Document{
		ClientName:              "Acme Agent",
		ClientURI:               "https://client.example.com",
		RedirectURIs:            []string{cimdRedirect},
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethod: "none",
	}
}

func TestClientRowID(t *testing.T) {
	registered := "7c1b9f0e-6a58-4d1e-8f5b-0a1f6f0c2b11"
	id, err := ClientRowID(registered)
	require.NoError(t, err)
	require.Equal(t, registered, id.String())

	id, err = ClientRowID(cimdClientURL)
	require.NoError(t, err)
	require.Equal(t, models.MetadataClientID(cimdClientURL), id)

	other, err := ClientRowID("https://client.example.com/oauth/other.json")
	require.NoError(t, err)
	require.NotEqual(t, id, other, "each URL has its own row")

	for _, bad := range []string{"", "not-a-uuid", "http://client.example.com/c.json", "https://client.example.com/", "https://u:p@client.example.com/c.json", "https://client.example.com/c.json#x"} {
		_, err := ClientRowID(bad)
		require.Error(t, err, bad)
	}
}

func TestCheckClientMayUseResourceAcceptsMetadataDocumentClients(t *testing.T) {
	client := &models.OAuthServerClient{RegistrationType: models.OAuthServerRegistrationMetadataDocument}
	require.NoError(t, checkClientMayUseResource(client, appResource, []string{appResource}))
	require.False(t, clientVerified(client), "a metadata document client is not an administrator registered one")
}

func TestNewClientDetailsReportsTheRegistrationType(t *testing.T) {
	metaURL := cimdClientURL
	dynamic := newClientDetails(&models.OAuthServerClient{RegistrationType: models.OAuthServerRegistrationDynamic})
	require.Equal(t, "dynamic", dynamic.RegistrationType)
	require.False(t, dynamic.Verified)

	manual := newClientDetails(&models.OAuthServerClient{RegistrationType: models.OAuthServerRegistrationManual})
	require.Equal(t, "manual", manual.RegistrationType)
	require.True(t, manual.Verified)

	doc := newClientDetails(&models.OAuthServerClient{RegistrationType: models.OAuthServerRegistrationMetadataDocument, MetadataURL: &metaURL})
	require.Equal(t, "metadata_document", doc.RegistrationType)
	require.Equal(t, cimdClientURL, doc.ID, "the client is shown by its client_id URL, not its row id")
}

func TestAuthorizeClientRefusesWithoutTouchingTheDatabase(t *testing.T) {
	cases := map[string]struct {
		clientID, redirect string
		fetcher            *fakeMetadataFetcher
		status             int
		fetched            int
	}{
		"http scheme":       {"http://client.example.com/c.json", cimdRedirect, &fakeMetadataFetcher{doc: goodDocument()}, http.StatusBadRequest, 0},
		"no path":           {"https://client.example.com/", cimdRedirect, &fakeMetadataFetcher{doc: goodDocument()}, http.StatusBadRequest, 0},
		"redirect not in":   {cimdClientURL, "https://evil.example/cb", &fakeMetadataFetcher{doc: goodDocument()}, http.StatusBadRequest, 1},
		"redirect near":     {cimdClientURL, cimdRedirect + "/", &fakeMetadataFetcher{doc: goodDocument()}, http.StatusBadRequest, 1},
		"invalid document":  {cimdClientURL, cimdRedirect, &fakeMetadataFetcher{err: errors.New("bad")}, http.StatusBadRequest, 1},
		"transient failure": {cimdClientURL, cimdRedirect, &fakeMetadataFetcher{err: &cimd.Error{Message: "down", Transient: true}}, http.StatusServiceUnavailable, 1},
	}
	for name, c := range cases {
		s := &Server{metadata: cimd.NewResolverWith(c.fetcher)}
		_, err := s.authorizeClient(context.Background(), &AuthorizeParams{ClientID: c.clientID, RedirectURI: c.redirect})
		var he *apierrors.HTTPError
		require.ErrorAs(t, err, &he, name)
		require.Equal(t, c.status, he.HTTPStatus, name)
		require.Equal(t, c.fetched, c.fetcher.calls, name)
	}
}

// authorizeRequest is a GET /oauth/authorize for the app resource.
func authorizeRequest(clientID, redirect string) *http.Request {
	q := url.Values{
		"client_id": {clientID}, "redirect_uri": {redirect}, "response_type": {"code"},
		"resource": {appResource}, "scope": {"mcp:read"}, "state": {"s"},
		"code_challenge": {pkceChallenge}, "code_challenge_method": {"S256"},
	}
	return httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil)
}

func TestAuthorizeWithAMetadataDocumentClient(t *testing.T) {
	cfg, err := conf.LoadGlobalKeepingEnv(oauthServerTestConfig)
	require.NoError(t, err)
	conn, err := test.SetupDBConnection(cfg)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, models.TruncateAll(conn))

	cfg.SiteURL = "https://app.example.com"
	cfg.API.ExternalURL = "https://api.example.com"
	cfg.OAuthServer.Enabled = true
	cfg.OAuthServer.AuthorizationPath = "https://api.example.com/studio/oauth/consent"
	// Dynamic registration is off for the app resource: a metadata document client still gets in.
	cfg.OAuthServer.AllowDynamicRegistration = false
	cfg.OAuthServer.DynamicRegistrationResources = []string{appResource}

	server := NewServer(cfg, conn, tokens.NewService(cfg, &v0hooks.Manager{}))
	fetcher := &fakeMetadataFetcher{doc: goodDocument()}
	server.metadata = cimd.NewResolverWith(fetcher)

	w := httptest.NewRecorder()
	require.NoError(t, server.OAuthServerAuthorize(w, authorizeRequest(cimdClientURL, cimdRedirect)))
	require.Equal(t, http.StatusFound, w.Code)
	require.Contains(t, w.Header().Get("Location"), "authorization_id=")

	row, err := models.FindOAuthServerClientByID(conn, models.MetadataClientID(cimdClientURL))
	require.NoError(t, err)
	require.Equal(t, models.OAuthServerRegistrationMetadataDocument, row.RegistrationType)
	require.Equal(t, cimdClientURL, *row.MetadataURL)
	require.True(t, row.IsPublic())
	require.Equal(t, models.TokenEndpointAuthMethodNone, row.TokenEndpointAuthMethod)
	require.Equal(t, "Acme Agent", *row.ClientName)

	// The row id is not a way in: it would skip the refetch and the fetch rate limit.
	byID := httptest.NewRecorder()
	idErr := server.OAuthServerAuthorize(byID, authorizeRequest(row.ID.String(), cimdRedirect))
	var idHE *apierrors.HTTPError
	require.ErrorAs(t, idErr, &idHE)
	require.Equal(t, http.StatusBadRequest, idHE.HTTPStatus)

	// A later fetch rewrites the row and keeps its id, so grants that reference it stay valid.
	fetcher.doc.ClientName = "Acme Agent 2"
	other := goodDocument().RedirectURIs
	fetcher.doc.RedirectURIs = append(other, "https://client.example.com/callback2")
	server.metadata = cimd.NewResolverWith(fetcher)
	w = httptest.NewRecorder()
	require.NoError(t, server.OAuthServerAuthorize(w, authorizeRequest(cimdClientURL, "https://client.example.com/callback2")))
	again, err := models.FindOAuthServerClientByID(conn, row.ID)
	require.NoError(t, err)
	require.Equal(t, "Acme Agent 2", *again.ClientName)
	require.Len(t, again.GetRedirectURIs(), 2)

	// Deleting the row blocks the URL, and a fetch does not bring it back.
	now := time.Now()
	again.DeletedAt = &now
	require.NoError(t, conn.UpdateOnly(again, "deleted_at"))
	server.metadata = cimd.NewResolverWith(fetcher)
	w = httptest.NewRecorder()
	err = server.OAuthServerAuthorize(w, authorizeRequest(cimdClientURL, cimdRedirect))
	var he *apierrors.HTTPError
	require.ErrorAs(t, err, &he)
	require.Equal(t, http.StatusBadRequest, he.HTTPStatus)
	_, err = models.FindOAuthServerClientByID(conn, row.ID)
	require.True(t, models.IsNotFoundError(err))
}

func TestClientResponseShowsTheMetadataURL(t *testing.T) {
	u := cimdClientURL
	doc := oauthServerClientToResponse(&models.OAuthServerClient{RegistrationType: models.OAuthServerRegistrationMetadataDocument, MetadataURL: &u})
	require.Equal(t, "metadata_document", doc.RegistrationType)
	require.Equal(t, cimdClientURL, doc.MetadataURL)

	dynamic := oauthServerClientToResponse(&models.OAuthServerClient{RegistrationType: models.OAuthServerRegistrationDynamic})
	require.Empty(t, dynamic.MetadataURL)
}
