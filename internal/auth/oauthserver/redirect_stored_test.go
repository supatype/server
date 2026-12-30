package oauthserver

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
)

// A stored redirect address is read again under the client's own rule, so only addresses that rule
// accepts are offered to a redirect.
func TestStoredRedirectURIsFollowClientRule(t *testing.T) {
	const good = "https://app.example.com/cb"
	cases := []struct {
		registrationType, stored, requested string
		want                                bool
	}{
		{"dynamic", good + ",javascript://x/cb", "javascript://x/cb", false},
		{"manual", good + ",data://x/cb", "data://x/cb", false},
		{"dynamic", good + ",http://other.example/cb", "http://other.example/cb", false},
		{"dynamic", good + ",myapp://callback", "myapp://callback", false},
		{"metadata_document", good + ",myapp://callback", "myapp://callback", false},
		{"manual", good + ",myapp://callback", "myapp://callback", true},
		{"dynamic", good + ",myapp://callback", good, true},
		{"dynamic", good + ",http://localhost:3000/cb", "http://localhost:4000/cb", true},
	}
	s := &Server{}
	for _, c := range cases {
		client := &models.OAuthServerClient{RegistrationType: c.registrationType, RedirectURIs: c.stored}
		require.Equal(t, c.want, s.isValidRedirectURI(client, c.requested), "%s %s", c.registrationType, c.requested)
	}
}

func TestRegisterRefusesSeparatorsInRedirectURI(t *testing.T) {
	for _, registrationType := range []string{"dynamic", "manual"} {
		for _, uri := range []string{"https://app.example/a,b", "https://app.example/a b", "https://app.example/cb\u00a0"} {
			params := &OAuthServerClientRegisterParams{RedirectURIs: []string{uri}, RegistrationType: registrationType}
			require.Error(t, params.validate(), "register %s %q", registrationType, uri)

			update := &OAuthServerClientUpdateParams{RedirectURIs: &[]string{uri}}
			require.Error(t, update.validate(registrationType), "update %s %q", registrationType, uri)
		}
	}
}

const refusedStoredURI = "myapp://callback"

// refusedRedirectAuthorization is a client and a pending authorization as rows already in the database
// may hold them.
func (ts *OAuthClientTestSuite) refusedRedirectAuthorization(user *models.User) *models.OAuthServerAuthorization {
	client, _ := ts.createTestOAuthClient()
	client.RedirectURIs += "," + refusedStoredURI
	require.NoError(ts.T(), models.UpdateOAuthServerClient(ts.DB, client))
	authz := models.NewOAuthServerAuthorization(models.NewOAuthServerAuthorizationParams{
		ClientID:    client.ID,
		RedirectURI: refusedStoredURI,
		Scope:       "openid",
		TTL:         10 * time.Minute,
	})
	require.NoError(ts.T(), models.CreateOAuthServerAuthorization(ts.DB, authz))
	if user != nil {
		require.NoError(ts.T(), authz.SetUser(ts.DB, user.ID))
	}
	return authz
}

func (ts *OAuthClientTestSuite) TestConsentRefusesStoredRedirect() {
	user := ts.createTestUser("stored@example.com")
	for _, action := range []string{"approve", "deny"} {
		authz := ts.refusedRedirectAuthorization(user)
		w, err := ts.consent(user, authz, action, nil)
		require.ErrorContains(ts.T(), err, "invalid redirect_uri", action)
		require.NotContains(ts.T(), w.Body.String(), refusedStoredURI, action)
	}
}

func (ts *OAuthClientTestSuite) TestPlatformConsentRefusesStoredRedirect() {
	user := ts.createTestUser("stored-platform@example.com")
	require.NoError(ts.T(), user.Confirm(ts.DB))
	for _, action := range []OAuthServerConsentAction{"approve", "deny"} {
		authz := ts.refusedRedirectAuthorization(nil)
		tx := ts.DB.WithContext(context.Background())
		redirect, err := ts.Server.decideForPlatform(tx, authz.AuthorizationID, platformDecision{UserID: user.ID, Action: action})
		require.ErrorContains(ts.T(), err, "invalid redirect_uri", string(action))
		require.Empty(ts.T(), redirect, string(action))
	}
}

// An update is held to the rule of the client it changes, so it never stores an address the client
// could not then use.
func (ts *OAuthClientTestSuite) TestUpdateFollowsClientRule() {
	uris := []string{refusedStoredURI}
	update := func(registrationType string) (*models.OAuthServerClient, error) {
		client, _, err := ts.Server.registerOAuthServerClient(context.Background(), &OAuthServerClientRegisterParams{
			RedirectURIs:     []string{"https://example.com/callback"},
			RegistrationType: registrationType,
		})
		require.NoError(ts.T(), err)
		return ts.Server.updateOAuthServerClient(context.Background(), client.ID, &OAuthServerClientUpdateParams{RedirectURIs: &uris})
	}

	_, err := update("dynamic")
	require.ErrorContains(ts.T(), err, "invalid redirect_uri")

	updated, err := update("manual")
	require.NoError(ts.T(), err)
	require.Equal(ts.T(), uris, updated.GetRedirectURIs())
}
