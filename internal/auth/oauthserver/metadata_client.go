package oauthserver

import (
	"context"
	"errors"
	"net/http"

	"github.com/gofrs/uuid"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/cimd"
)

// ClientRowID is the oauth_clients id for a client_id as a client sends it: a UUID for a registered
// client, or the URL of a Client ID Metadata Document, which maps to the row made for that URL. It
// does no network access; a URL that has never been through the authorization endpoint has no row,
// so a lookup by this id finds nothing.
func ClientRowID(clientID string) (uuid.UUID, error) {
	if cimd.IsClientIDURL(clientID) {
		if _, err := cimd.ValidateURL(clientID); err != nil {
			return uuid.Nil, err
		}
		return models.MetadataClientID(clientID), nil
	}
	return uuid.FromString(clientID)
}

// resolveMetadataClient fetches (or reuses a cached copy of) the metadata document at clientIDURL,
// checks redirectURI against it, and returns the client row written from it. The requested redirect
// URI is checked before the row is written, so a request that cannot succeed leaves nothing behind.
func (s *Server) resolveMetadataClient(ctx context.Context, clientIDURL, redirectURI string) (*models.OAuthServerClient, error) {
	doc, err := s.metadata.Resolve(ctx, clientIDURL)
	if err != nil {
		return nil, metadataFetchError(err)
	}
	if !doc.HasRedirectURI(redirectURI) {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "invalid redirect_uri")
	}
	client, err := models.UpsertMetadataDocumentClient(s.db.WithContext(ctx), models.MetadataClientParams{
		MetadataURL:  clientIDURL,
		Name:         doc.ClientName,
		ClientURI:    doc.ClientURI,
		RedirectURIs: doc.RedirectURIs,
		GrantTypes:   doc.GrantTypes,
	})
	if err != nil {
		if models.IsNotFoundError(err) {
			return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeOAuthClientNotFound, "this client_id is not accepted by this server")
		}
		return nil, apierrors.NewInternalServerError("error saving client").WithInternalError(err)
	}
	if !cimd.RowIsFor(client.RegistrationType, models.OAuthServerRegistrationMetadataDocument, client.MetadataURL, clientIDURL) {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeOAuthClientNotFound, "this client_id is not accepted by this server")
	}
	return client, nil
}

// metadataFetchError maps a resolver failure to a response. None of them is redirected to the
// client: the redirect URI has not been checked against anything the server trusts yet. A transient
// failure is a 503, anything else a 400 that says why the document was refused.
func metadataFetchError(err error) error {
	var cerr *cimd.Error
	if errors.As(err, &cerr) && cerr.Transient {
		return apierrors.NewHTTPError(http.StatusServiceUnavailable, apierrors.ErrorCodeOAuthClientNotFound,
			"could not fetch the client metadata document, try again")
	}
	return apierrors.NewBadRequestError(apierrors.ErrorCodeOAuthClientNotFound, "invalid client_id: %s", err.Error())
}

// authorizeClient finds the client an authorization request is for: a registered client by its
// UUID, or a metadata document client by fetching its document. Both work whether or not dynamic
// registration is switched on, since neither goes through the registration endpoint.
func (s *Server) authorizeClient(ctx context.Context, params *AuthorizeParams) (*models.OAuthServerClient, error) {
	if cimd.IsClientIDURL(params.ClientID) {
		if _, err := cimd.ValidateURL(params.ClientID); err != nil {
			return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeOAuthClientNotFound, "invalid client_id: %s", err.Error())
		}
		return s.resolveMetadataClient(ctx, params.ClientID, params.RedirectURI)
	}
	clientID, err := uuid.FromString(params.ClientID)
	if err != nil {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeOAuthClientNotFound, "invalid client_id format")
	}
	client, err := s.getOAuthServerClient(ctx, clientID)
	if err != nil {
		if models.IsNotFoundError(err) {
			return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeOAuthClientNotFound, "invalid client_id")
		}
		return nil, apierrors.NewInternalServerError("error validating client").WithInternalError(err)
	}
	// A metadata document client is named by its URL. Its row id would skip the refetch and the fetch
	// rate limit that the URL goes through, so the id form is not accepted here. The token endpoint and
	// refresh still map the URL to the row.
	if client.RegistrationType == models.OAuthServerRegistrationMetadataDocument {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeOAuthClientNotFound, "invalid client_id")
	}
	return client, nil
}
