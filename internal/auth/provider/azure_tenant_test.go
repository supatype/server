package provider

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
	"golang.org/x/oauth2"
)

func azureFor(t *testing.T, tenantURL string) *azureProvider {
	t.Helper()
	p, err := NewAzureProvider(conf.OAuthProviderConfiguration{
		Enabled: true, ClientID: []string{"client"}, Secret: "secret", RedirectURI: "https://app.example.com/cb", URL: tenantURL,
	}, "", nil)
	require.NoError(t, err)
	return p.(*azureProvider)
}

// A provider configured for one tenant accepts that tenant's issuer only.
func TestAzureTenantSetsTheExpectedIssuer(t *testing.T) {
	const tenant = "https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555"
	p := azureFor(t, tenant)
	require.Equal(t, tenant+"/v2.0", p.ExpectedIssuer)

	payload := base64.RawURLEncoding.EncodeToString([]byte(
		`{"iss":"https://login.microsoftonline.com/99999999-2222-3333-4444-555555555555/v2.0"}`))
	token := (&oauth2.Token{}).WithExtra(map[string]any{"id_token": "e30." + payload + ".sig"})
	_, err := p.GetUserData(context.Background(), token)
	require.ErrorContains(t, err, "does not match expected issuer")
}

// A tenant named by anything but its ID, and the shared endpoints, name no one issuer.
func TestAzureWithoutATenantIDExpectsNoIssuer(t *testing.T) {
	for _, url := range []string{
		"",
		"https://login.microsoftonline.com/common",
		"https://login.microsoftonline.com/organizations",
		"https://login.microsoftonline.com/consumers",
		"https://login.microsoftonline.com/contoso.onmicrosoft.com",
		"http://127.0.0.1:9999",
	} {
		require.Empty(t, azureFor(t, url).ExpectedIssuer, url)
	}
}
