package oauthserver

import (
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gofrs/uuid"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/shared"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/observability"
	"github.com/supatype/server/internal/utilities"
)

// Platform consent: a platform control plane (Supatype Cloud) answers an authorization for a
// project user it names, server to server. The person approves on the platform's own page with
// their platform session; the platform has already checked their membership and found the project
// user they are linked to. This server trusts the platform for that, and only that, because it
// holds the token derived for this project alone (RequirePlatformConsentToken). Every check on
// the authorization and the user is still made here.
//
//	GET  /oauth/platform/authorizations/{authorization_id}           what is being asked
//	POST /oauth/platform/authorizations/{authorization_id}/consent   {"user_id", "action"}

// maxPlatformDecisionBody bounds the decision body; it is two short fields.
const maxPlatformDecisionBody = 4096

// PlatformAuthorizationResponse is what the platform shows the person before they answer.
type PlatformAuthorizationResponse struct {
	AuthorizationID string                `json:"authorization_id"`
	RedirectURI     string                `json:"redirect_uri"`
	Client          ClientDetailsResponse `json:"client"`
	Scope           string                `json:"scope"`
	Resource        string                `json:"resource,omitempty"`
	ExpiresAt       time.Time             `json:"expires_at"`
}

func platformAuthorizationResponse(auth *models.OAuthServerAuthorization) PlatformAuthorizationResponse {
	out := PlatformAuthorizationResponse{
		AuthorizationID: auth.AuthorizationID,
		RedirectURI:     auth.RedirectURI,
		Scope:           auth.Scope,
		Resource:        utilities.StringValue(auth.Resource),
		ExpiresAt:       auth.ExpiresAt,
	}
	if auth.Client != nil {
		out.Client = newClientDetails(auth.Client)
	}
	return out
}

// PlatformGetAuthorization answers what an authorization asks for. It reads only: no user is bound
// and nothing is approved, so looking cannot change the outcome.
func (s *Server) PlatformGetAuthorization(w http.ResponseWriter, r *http.Request) error {
	db := s.db.WithContext(r.Context())
	authorizationID := chi.URLParam(r, "authorization_id")
	observability.LogEntrySetField(r, "authorization_id", authorizationID)
	auth, err := s.validateAndFindAuthorization(r, db, authorizationID)
	if err != nil {
		return err
	}
	return shared.SendJSON(w, http.StatusOK, platformAuthorizationResponse(auth))
}

// PlatformConsent answers an authorization for the project user the platform names.
func (s *Server) PlatformConsent(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPlatformDecisionBody))
	if err != nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeBadJSON, "could not read the body")
	}
	decision, err := parsePlatformDecision(body)
	if err != nil {
		return err
	}
	authorizationID := chi.URLParam(r, "authorization_id")
	observability.LogEntrySetField(r, "authorization_id", authorizationID)
	observability.LogEntrySetField(r, "oauth_consent_action", string(decision.Action))
	observability.LogEntrySetField(r, "oauth_consent_via", "platform")

	var redirectURL string
	err = s.db.WithContext(r.Context()).Transaction(func(tx *storage.Connection) error {
		var terr error
		redirectURL, terr = s.decideForPlatform(tx, authorizationID, decision)
		return terr
	})
	if isExpiredRefusal(err) {
		s.markExpired(r, authorizationID)
	}
	if err != nil {
		return err
	}
	return shared.SendJSON(w, http.StatusOK, ConsentResponse{RedirectURL: redirectURL})
}

// markExpired records an authorization found expired. Outside the refused transaction, which
// rolls back; best effort, since an expired authorization is refused whatever its status says.
func (s *Server) markExpired(r *http.Request, authorizationID string) {
	db := s.db.WithContext(r.Context())
	auth, err := models.FindOAuthServerAuthorizationByID(db, authorizationID)
	if err == nil && auth.Status == models.OAuthServerAuthorizationPending {
		err = auth.MarkExpired(db)
	}
	if err != nil {
		observability.GetLogEntry(r).Entry.WithError(err).Warn("failed to mark authorization as expired")
	}
}

// decideForPlatform runs in one transaction with the authorization row locked, so two decisions
// on the same authorization cannot both see it pending.
func (s *Server) decideForPlatform(tx *storage.Connection, authorizationID string, decision platformDecision) (string, error) {
	auth, err := lockAuthorization(tx, authorizationID)
	if err != nil {
		return "", err
	}
	if err := checkPlatformAuthorization(auth, decision.UserID, time.Now()); err != nil {
		return "", err
	}
	if err := s.checkStoredRedirect(auth); err != nil {
		return "", err
	}
	user, err := findPlatformUser(tx, decision.UserID)
	if err != nil {
		return "", err
	}
	if err := checkPlatformUser(user); err != nil {
		return "", err
	}
	if err := auth.SetUser(tx, user.ID); err != nil {
		return "", apierrors.NewInternalServerError("error binding authorization").WithInternalError(err)
	}
	if decision.Action == OAuthServerConsentActionApprove {
		return s.approveForPlatform(tx, auth, user.ID)
	}
	return s.denyForPlatform(tx, auth)
}

func (s *Server) approveForPlatform(tx *storage.Connection, auth *models.OAuthServerAuthorization, userID uuid.UUID) (string, error) {
	// This route carries no scope choice, so a resource that needs one (organisations) is refused here.
	if err := s.applyGrantedScope(tx, auth, nil); err != nil {
		return "", err
	}
	if err := auth.Approve(tx); err != nil {
		return "", apierrors.NewInternalServerError("error approving authorization").WithInternalError(err)
	}
	consent := models.NewOAuthServerConsent(userID, auth.ClientID, auth.GetScopeList())
	if err := models.UpsertOAuthServerConsent(tx, consent); err != nil {
		return "", apierrors.NewInternalServerError("error storing consent").WithInternalError(err)
	}
	return s.buildSuccessRedirectURL(auth), nil
}

func (s *Server) denyForPlatform(tx *storage.Connection, auth *models.OAuthServerAuthorization) (string, error) {
	if err := auth.Deny(tx); err != nil {
		return "", apierrors.NewInternalServerError("error denying authorization").WithInternalError(err)
	}
	state := utilities.StringValue(auth.State)
	return buildErrorRedirectURL(auth.RedirectURI, oAuth2ErrorAccessDenied, "User denied the request", state, s.issuerOf(auth)), nil
}

// lockAuthorization takes the authorization's row lock for the rest of the transaction, then
// reads it. Nil, with no error, when there is no such authorization.
func lockAuthorization(tx *storage.Connection, authorizationID string) (*models.OAuthServerAuthorization, error) {
	if authorizationID == "" {
		return nil, nil
	}
	lock := "SELECT id FROM " + (models.OAuthServerAuthorization{}).TableName() + " WHERE authorization_id = ? FOR UPDATE"
	if err := tx.RawQuery(lock, authorizationID).Exec(); err != nil {
		return nil, apierrors.NewInternalServerError("error locking authorization").WithInternalError(err)
	}
	auth, err := models.FindOAuthServerAuthorizationByID(tx, authorizationID)
	if models.IsNotFoundError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, apierrors.NewInternalServerError("error finding authorization").WithInternalError(err)
	}
	return auth, nil
}

// findPlatformUser reads the named project user. Nil, with no error, when there is none.
func findPlatformUser(tx *storage.Connection, userID uuid.UUID) (*models.User, error) {
	user, err := models.FindUserByID(tx, userID)
	if models.IsNotFoundError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, apierrors.NewInternalServerError("error finding user").WithInternalError(err)
	}
	return user, nil
}
