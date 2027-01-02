package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gofrs/uuid"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/utilities"
)

// Per-user API keys for the app MCP (/mcp/v1). They are made here, by the signed-in end user, and
// exchanged for a short app-resource token by the MCP's gateway. These routes take a normal user
// token: parseJWTClaims refuses a token issued for the MCP, and requireAuthentication refuses any
// client's token, so a key cannot make another key.

type mcpKeyCreateParams struct {
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
}

// mcpKeyCreated is the one response that carries the key itself.
type mcpKeyCreated struct {
	ID        uuid.UUID `json:"id"`
	Key       string    `json:"key"`
	Name      string    `json:"name"`
	Scopes    []string  `json:"scopes"`
	CreatedAt time.Time `json:"created_at"`
}

// mcpKeyListItem is a key as listed: everything but the key.
type mcpKeyListItem struct {
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

func newMCPKeyCreated(k *models.MCPAPIKey, plaintext string) mcpKeyCreated {
	return mcpKeyCreated{ID: k.ID, Key: plaintext, Name: k.Name, Scopes: []string(k.Scopes), CreatedAt: k.CreatedAt}
}

func newMCPKeyListItem(k *models.MCPAPIKey) mcpKeyListItem {
	return mcpKeyListItem{ID: k.ID, Name: k.Name, Scopes: []string(k.Scopes), CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt}
}

// parseMCPKeyCreateParams reads and validates a create request. It touches no database.
func parseMCPKeyCreateParams(body []byte) (string, []string, error) {
	var params mcpKeyCreateParams
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&params); err != nil {
		return "", nil, apierrors.NewBadRequestError(apierrors.ErrorCodeBadJSON, "Could not parse request body as JSON: %v", err)
	}
	name, err := models.ValidateMCPAPIKeyName(params.Name)
	if err != nil {
		return "", nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", err.Error())
	}
	scopes, err := models.NormaliseMCPAPIKeyScopes(params.Scopes)
	if err != nil {
		return "", nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", err.Error())
	}
	return name, scopes, nil
}

// MCPKeysList handles GET /user/mcp-keys: the signed-in user's active keys.
func (a *API) MCPKeysList(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	user := getUser(ctx)
	keys, err := models.FindActiveMCPAPIKeysByUser(a.db.WithContext(ctx), user.ID)
	if err != nil {
		return apierrors.NewInternalServerError("Error listing MCP API keys").WithInternalError(err)
	}
	items := make([]mcpKeyListItem, 0, len(keys))
	for _, k := range keys {
		items = append(items, newMCPKeyListItem(k))
	}
	return sendJSON(w, http.StatusOK, items)
}

// checkMCPKeyAAL applies checkNewSignInAAL to making an MCP API key.
func checkMCPKeyAAL(highest models.AuthenticatorAssuranceLevel, session *models.Session) error {
	return checkNewSignInAAL(highest, session, "create an MCP API key")
}

// checkNewSignInAAL refuses a user who has MFA set up and is signed in without it: a key or a
// passkey is a long lived way to sign in, so it must not be made from a weaker sign-in than the
// account can give.
func checkNewSignInAAL(highest models.AuthenticatorAssuranceLevel, session *models.Session, action string) error {
	if highest == models.AAL2 && (session == nil || !session.IsAAL2()) {
		return apierrors.NewForbiddenError(apierrors.ErrorCodeInsufficientAAL, "AAL2 required to %s when MFA is enabled", action)
	}
	return nil
}

// checkMCPKeyCap refuses the key after the last one a user may hold.
func checkMCPKeyCap(active int) error {
	if active >= models.MaxActiveMCPAPIKeysPerUser {
		return apierrors.NewForbiddenError(apierrors.ErrorCodeMCPAPIKeyLimit,
			"You can have at most %d active MCP API keys, revoke one to create another", models.MaxActiveMCPAPIKeysPerUser)
	}
	return nil
}

// MCPKeyCreate handles POST /user/mcp-keys. The key is in this response and nowhere after it.
func (a *API) MCPKeyCreate(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	user := getUser(ctx)
	if err := checkMCPKeyAAL(user.HighestPossibleAAL(), getSession(ctx)); err != nil {
		return err
	}

	body, err := utilities.GetBodyBytes(r)
	if err != nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeBadJSON, "Could not read request body")
	}
	name, scopes, err := parseMCPKeyCreateParams(body)
	if err != nil {
		return err
	}

	plaintext, hash, err := models.GenerateMCPAPIKey()
	if err != nil {
		return apierrors.NewInternalServerError("Error generating MCP API key").WithInternalError(err)
	}
	key := models.NewMCPAPIKey(user.ID, name, scopes, hash)

	err = a.db.WithContext(ctx).Transaction(func(tx *storage.Connection) error {
		active, terr := models.CountActiveMCPAPIKeysByUser(tx, user.ID)
		if terr != nil {
			return terr
		}
		if terr := checkMCPKeyCap(active); terr != nil {
			return terr
		}
		if terr := models.CreateMCPAPIKey(tx, key); terr != nil {
			return terr
		}
		return models.NewAuditLogEntry(a.config.AuditLog, r, tx, user, models.MCPAPIKeyCreatedAction, "", map[string]interface{}{
			"mcp_api_key_id": key.ID.String(),
			"scopes":         scopes,
		})
	})
	var refused *apierrors.HTTPError
	if errors.As(err, &refused) {
		return refused
	}
	if err != nil {
		return apierrors.NewInternalServerError("Error creating MCP API key").WithInternalError(err)
	}
	w.Header().Set("Cache-Control", "no-store")
	return sendJSON(w, http.StatusCreated, newMCPKeyCreated(key, plaintext))
}

// MCPKeyRevoke handles DELETE /user/mcp-keys/{id}. A key that is not the user's answers 404.
func (a *API) MCPKeyRevoke(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	user := getUser(ctx)

	id, err := uuid.FromString(chi.URLParam(r, "id"))
	if err != nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "invalid key id")
	}

	var revoked bool
	err = a.db.WithContext(ctx).Transaction(func(tx *storage.Connection) error {
		var terr error
		revoked, terr = models.RevokeMCPAPIKey(tx, user.ID, id)
		if terr != nil || !revoked {
			return terr
		}
		return models.NewAuditLogEntry(a.config.AuditLog, r, tx, user, models.MCPAPIKeyRevokedAction, "", map[string]interface{}{
			"mcp_api_key_id": id.String(),
		})
	})
	if err != nil {
		return apierrors.NewInternalServerError("Error revoking MCP API key").WithInternalError(err)
	}
	if !revoked {
		return apierrors.NewNotFoundError(apierrors.ErrorCodeMCPAPIKeyNotFound, "MCP API key not found")
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
