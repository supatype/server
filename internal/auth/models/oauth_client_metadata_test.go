package models

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/storage/test"
	"github.com/supatype/server/internal/conf"
)

func TestUpsertMetadataDocumentClient(t *testing.T) {
	cfg, err := conf.LoadGlobalKeepingEnv(modelsTestConfig)
	require.NoError(t, err)
	conn, err := test.SetupDBConnection(cfg)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, TruncateAll(conn))

	const url = "https://app.example.com/oauth/client.json"
	params := MetadataClientParams{
		MetadataURL:  url,
		Name:         "Example",
		ClientURI:    "https://app.example.com",
		RedirectURIs: []string{"https://app.example.com/cb"},
		GrantTypes:   []string{"authorization_code"},
	}

	first, err := UpsertMetadataDocumentClient(conn, params)
	require.NoError(t, err)
	require.Equal(t, MetadataClientID(url), first.ID)
	require.Equal(t, OAuthServerRegistrationMetadataDocument, first.RegistrationType)
	require.Equal(t, OAuthServerClientTypePublic, first.ClientType)
	require.Equal(t, TokenEndpointAuthMethodNone, first.TokenEndpointAuthMethod)
	require.NotNil(t, first.MetadataURL)
	require.Equal(t, url, *first.MetadataURL)
	require.Equal(t, "https://app.example.com/cb", first.RedirectURIs)

	params.RedirectURIs = []string{"https://app.example.com/cb", "https://app.example.com/cb2"}
	params.Name = ""
	second, err := UpsertMetadataDocumentClient(conn, params)
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
	require.Equal(t, "https://app.example.com/cb,https://app.example.com/cb2", second.RedirectURIs)
	require.Nil(t, second.ClientName)

	require.NoError(t, conn.RawQuery("UPDATE oauth_clients SET deleted_at = now() WHERE id = ?", first.ID).Exec())
	_, err = UpsertMetadataDocumentClient(conn, params)
	require.Error(t, err)
	require.True(t, IsNotFoundError(err), "a blocked URL must stay blocked, got %v", err)
}
