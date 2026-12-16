package oauthserver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
)

func TestIsValidRedirectURILoopbackAllowsAnyPort(t *testing.T) {
	client := &models.OAuthServerClient{RedirectURIs: "https://app.example.com/cb,http://127.0.0.1/callback"}
	s := &Server{}
	require.True(t, s.isValidRedirectURI(client, "http://127.0.0.1:65010/callback"), "a native client uses an ephemeral loopback port")
	require.True(t, s.isValidRedirectURI(client, "https://app.example.com/cb"))
	require.False(t, s.isValidRedirectURI(client, "http://127.0.0.1:65010/other"))
	require.False(t, s.isValidRedirectURI(client, "https://app.example.com:8443/cb"))
}
