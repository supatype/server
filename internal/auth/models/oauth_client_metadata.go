package models

import (
	"strings"

	"github.com/gobuffalo/pop/v6"
	"github.com/gofrs/uuid"
	"github.com/pkg/errors"
	"github.com/supatype/server/internal/auth/storage"
)

// MetadataClientID is the oauth_clients id of the client whose client_id is the metadata document
// URL. It is the version 5 UUID of the URL in the URL namespace, so a URL always maps to one row and
// the grants, consents and sessions that reference that row survive a refetch of the document.
func MetadataClientID(metadataURL string) uuid.UUID {
	return uuid.NewV5(uuid.NamespaceURL, metadataURL)
}

// MetadataClientParams is what a fetched, validated metadata document says about a client.
type MetadataClientParams struct {
	MetadataURL  string
	Name         string
	ClientURI    string
	RedirectURIs []string
	GrantTypes   []string
}

// UpsertMetadataDocumentClient writes the client for a metadata document URL: it makes the row on
// first sight and rewrites it from the document on every later fetch. A row that was deleted is left
// deleted, which is how an administrator blocks a URL, and the call then returns a not found error.
//
// client_secret_hash is written as the empty string, as it is for every other public client: the
// column is nullable but OAuthServerClient.ClientSecretHash is a plain string, so a NULL cannot be read back.
func UpsertMetadataDocumentClient(tx *storage.Connection, p MetadataClientParams) (*OAuthServerClient, error) {
	id := MetadataClientID(p.MetadataURL)
	table := (&pop.Model{Value: OAuthServerClient{}}).TableName()
	err := tx.RawQuery(
		"INSERT INTO "+table+` (id, registration_type, client_type, token_endpoint_auth_method, client_secret_hash, redirect_uris, grant_types, client_name, client_uri, metadata_url, created_at, updated_at)
		VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, now(), now())
		ON CONFLICT (id) DO UPDATE SET
			redirect_uris = EXCLUDED.redirect_uris,
			grant_types = EXCLUDED.grant_types,
			client_name = EXCLUDED.client_name,
			client_uri = EXCLUDED.client_uri,
			updated_at = now()
		WHERE `+table+`.deleted_at IS NULL AND `+table+`.registration_type = ?`,
		id, OAuthServerRegistrationMetadataDocument, OAuthServerClientTypePublic, TokenEndpointAuthMethodNone,
		strings.Join(p.RedirectURIs, ","), strings.Join(p.GrantTypes, ","),
		nullable(p.Name), nullable(p.ClientURI), p.MetadataURL,
		OAuthServerRegistrationMetadataDocument,
	).Exec()
	if err != nil {
		return nil, errors.Wrap(err, "error saving metadata document client")
	}
	return FindOAuthServerClientByID(tx, id)
}

// nullable maps an empty string to NULL.
func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
