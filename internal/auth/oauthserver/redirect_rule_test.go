package oauthserver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A dynamically registered client may not claim a private-use scheme, which any app on the device
// could also claim. An administrator-registered client keeps the wider rule.
func TestRedirectURIRuleByRegistrationType(t *testing.T) {
	dynamic := &OAuthServerClientRegisterParams{RedirectURIs: []string{"myapp://callback"}, RegistrationType: "dynamic"}
	require.Error(t, dynamic.validate())

	dynamic.RedirectURIs = []string{"https://app.example/cb", "http://localhost:3000/cb"}
	require.NoError(t, dynamic.validate())

	manual := &OAuthServerClientRegisterParams{RedirectURIs: []string{"myapp://callback"}, RegistrationType: "manual"}
	require.NoError(t, manual.validate(), "a registered first-party app may use a private-use scheme")
}
