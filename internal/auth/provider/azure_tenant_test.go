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

// Microsoft writes a tenant's ID one way in its tokens, however the address is configured.
func TestAzureTenantIDIsReadInAnySpelling(t *testing.T) {
	const id = "9188040d-6c67-4c5b-b112-36a304b66dad"
	const login, external = "https://login.microsoftonline.com/" + id + "/v2.0", "https://" + id + ".ciamlogin.com/" + id + "/v2.0"
	for url, issuer := range map[string]string{
		"https://login.microsoftonline.com/9188040D-6C67-4C5B-B112-36A304B66DAD":                          login,
		"https://login.microsoftonline.com/9188040d6c674c5bb11236a304b66dad/":                             login,
		"https://Login.MicrosoftOnline.com/" + id:                                                         login,
		"https://9188040D-6C67-4C5B-B112-36A304B66DAD.ciamlogin.com/9188040D-6C67-4C5B-B112-36A304B66DAD": external,
		"https://" + id + ".ciamlogin.com/9188040d6c674c5bb11236a304b66dad":                               external,
		"https://contoso.ciamlogin.com/" + id:                                                             "",
	} {
		require.Equal(t, issuer, azureFor(t, url).ExpectedIssuer, url)
	}
}
