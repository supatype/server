package oauthserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gofrs/uuid"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
)

// The checks behind the platform consent routes (platform_consent.go), kept apart from the database
// so each refusal can be tested on its own.

// errAuthorizationExpired marks the refusal of an expired authorization, which the caller then
// records as expired. It answers as "not found", like every other path, so nothing leaks.
var errAuthorizationExpired = errors.New("authorization expired")

// isExpiredRefusal reports whether err is checkPlatformAuthorization refusing an expired authorization.
func isExpiredRefusal(err error) bool {
	var httpErr *apierrors.HTTPError
	return errors.As(err, &httpErr) && errors.Is(httpErr.InternalError, errAuthorizationExpired)
}

const bearerPrefix = "Bearer "

// platformTokenMatches reports whether the Authorization header carries exactly the configured
// token. An unconfigured token matches nothing, an empty bearer included.
func platformTokenMatches(configured, header string) bool {
	want := strings.TrimSpace(configured)
	if want == "" || !strings.HasPrefix(header, bearerPrefix) {
		return false
	}
	got := header[len(bearerPrefix):]
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// PlatformConsentEnabled reports whether the platform consent routes are mounted at all.
func (s *Server) PlatformConsentEnabled() bool {
	return strings.TrimSpace(s.config.OAuthServer.PlatformConsentToken) != ""
}

// RequirePlatformConsentToken admits only the platform holding this project's consent token.
func (s *Server) RequirePlatformConsentToken(w http.ResponseWriter, r *http.Request) (context.Context, error) {
	if !platformTokenMatches(s.config.OAuthServer.PlatformConsentToken, r.Header.Get("Authorization")) {
		return nil, apierrors.NewHTTPError(http.StatusUnauthorized, apierrors.ErrorCodeNoAuthorization, "invalid platform consent token")
	}
	return r.Context(), nil
}

func authorizationNotFound() *apierrors.HTTPError {
	return apierrors.NewNotFoundError(apierrors.ErrorCodeOAuthAuthorizationNotFound, "authorization not found")
}

// checkPending decides whether auth may still be answered: it exists, has not expired and is still
// pending, so a denial is final and an approval single use.
func checkPending(auth *models.OAuthServerAuthorization, now time.Time) error {
	if auth == nil {
		return authorizationNotFound()
	}
	if now.After(auth.ExpiresAt) {
		notFound := authorizationNotFound()
		notFound.InternalError = errAuthorizationExpired
		return notFound
	}
	if auth.Status != models.OAuthServerAuthorizationPending {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "authorization request is no longer pending")
	}
	return nil
}

// checkPlatformAuthorization decides whether auth may still be answered for userID: it is pending and
// is not already bound to somebody else.
func checkPlatformAuthorization(auth *models.OAuthServerAuthorization, userID uuid.UUID, now time.Time) error {
	if err := checkPending(auth, now); err != nil {
		return err
	}
	if auth.UserID != nil && *auth.UserID != userID {
		return authorizationNotFound()
	}
	return nil
}

// checkPlatformUser decides whether user may be the subject of an approval: a real, confirmed,
// non-anonymous account that is neither deleted nor banned.
func checkPlatformUser(user *models.User) error {
	unusable := func(why string) error {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeUserNotFound, "user_id is not a usable project user: %s", why)
	}
	switch {
	case user == nil:
		return unusable("no such user")
	case user.DeletedAt != nil:
		return unusable("deleted")
	case user.IsBanned():
		return unusable("banned")
	case user.IsAnonymous:
		return unusable("anonymous")
	case user.EmailConfirmedAt == nil:
		return unusable("email not confirmed")
	}
	return nil
}

// platformDecision is what the platform asks: answer for this project user, this way.
type platformDecision struct {
	UserID uuid.UUID
	Action OAuthServerConsentAction
}

// parsePlatformDecision reads `{"user_id": "<uuid>", "action": "approve"|"deny"}`.
func parsePlatformDecision(body []byte) (platformDecision, error) {
	var raw struct {
		UserID string                   `json:"user_id"`
		Action OAuthServerConsentAction `json:"action"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return platformDecision{}, apierrors.NewBadRequestError(apierrors.ErrorCodeBadJSON, "invalid JSON body")
	}
	id, err := uuid.FromString(strings.TrimSpace(raw.UserID))
	if err != nil || id == uuid.Nil {
		return platformDecision{}, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "user_id must be a project user id (uuid)")
	}
	if raw.Action != OAuthServerConsentActionApprove && raw.Action != OAuthServerConsentActionDeny {
		return platformDecision{}, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "action must be 'approve' or 'deny'")
	}
	return platformDecision{UserID: id, Action: raw.Action}, nil
}
