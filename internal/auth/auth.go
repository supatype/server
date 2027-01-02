package auth

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/gofrs/uuid"
	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/shared"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/tokenaud"
)

// requireAuthentication checks the bearer token of a route that acts for the account itself. A
// token issued to an OAuth client is refused: the user granted it scopes, not their account. Every
// route that takes a user token uses this unless it only reads the user.
func (a *API) requireAuthentication(w http.ResponseWriter, r *http.Request) (context.Context, error) {
	ctx, err := a.requireAuthenticationAllowOAuthClient(w, r)
	if err != nil {
		return ctx, err
	}
	return ctx, refuseOAuthClient(ctx)
}

// requireAuthenticationAllowOAuthClient is requireAuthentication for the routes an OAuth client may
// read: GET /user and the userinfo endpoint.
func (a *API) requireAuthenticationAllowOAuthClient(w http.ResponseWriter, r *http.Request) (context.Context, error) {
	token, err := a.extractBearerToken(r)
	if err != nil {
		return nil, err
	}

	ctx, err := a.parseJWTClaims(token, r)
	if err != nil {
		return ctx, err
	}

	ctx, err = a.maybeLoadUserOrSession(ctx)
	if err != nil {
		return ctx, err
	}
	return ctx, refuseBannedUser(getUser(ctx))
}

// refuseBannedUser refuses a banned user, whatever their access token says.
func refuseBannedUser(user *models.User) error {
	if user != nil && user.IsBanned() {
		return apierrors.NewForbiddenError(apierrors.ErrorCodeUserBanned, "User is banned")
	}
	return nil
}

// holdActiveUser locks the user for the rest of the transaction and reads them as they are now. One who
// was deleted, softly or outright, is answered with gone, and one who is banned is refused.
func holdActiveUser(tx *storage.Connection, id uuid.UUID, lock userLock, gone *HTTPError) (*models.User, error) {
	user, err := lock(tx, id)
	if models.IsNotFoundError(err) || (err == nil && user.DeletedAt != nil) {
		return nil, gone
	} else if err != nil {
		return nil, apierrors.NewInternalServerError("Database error locking user").WithInternalError(err)
	}
	return user, refuseBannedUser(user)
}

// readSessionAgain reads the session a request came with as it is now, and refuses one that has ended.
// A token that names no session has none to read. What ends the sessions of a user as it changes them
// holds the user's lock, so a caller that holds it sees the session before or after such a change.
func readSessionAgain(tx *storage.Connection, session *models.Session) (*models.Session, error) {
	if session == nil {
		return nil, nil
	}
	current, err := models.FindSessionByID(tx, session.ID, false)
	if models.IsNotFoundError(err) {
		return nil, apierrors.NewForbiddenError(apierrors.ErrorCodeSessionNotFound, "Session from session_id claim in JWT does not exist").WithInternalError(err)
	} else if err != nil {
		return nil, apierrors.NewInternalServerError("Database error finding session").WithInternalError(err)
	}
	return current, nil
}

// refuseOAuthClient refuses a token that belongs to a client rather than to the user's own sign-in.
// The session decides, since a token hook can change claims. A token with no session is a client's
// when it names one, as the app MCP's tokens made from an API key do.
func refuseOAuthClient(ctx context.Context) error {
	client := false
	if session := getSession(ctx); session != nil {
		client = session.IsOAuthClientSession()
	} else if claims := getClaims(ctx); claims != nil {
		client = claims.ClientID != ""
	}
	if client {
		return apierrors.NewForbiddenError(apierrors.ErrorCodeNoAuthorization, "OAuth client access tokens are not allowed on this endpoint")
	}
	return nil
}

func (a *API) requireNotAnonymous(w http.ResponseWriter, r *http.Request) (context.Context, error) {
	ctx := r.Context()
	claims := getClaims(ctx)
	if claims.IsAnonymous {
		return nil, apierrors.NewForbiddenError(apierrors.ErrorCodeNoAuthorization, "Anonymous user not allowed to perform these actions")
	}
	return ctx, nil
}

func (a *API) requireAdmin(ctx context.Context) (context.Context, error) {
	// Find the administrative user
	claims := getClaims(ctx)
	if claims == nil {
		return nil, apierrors.NewForbiddenError(apierrors.ErrorCodeBadJWT, "Invalid token")
	}

	adminRoles := a.config.JWT.AdminRoles

	if slices.Contains(adminRoles, claims.Role) {
		// successful authentication
		return withAdminUser(ctx, &models.User{Role: claims.Role, Email: storage.NullString(claims.Role)}), nil
	}

	return nil, apierrors.NewForbiddenError(apierrors.ErrorCodeNotAdmin, "User not allowed").
		WithInternalMessage(
			"this token needs to have one of the following roles: %v",
			strings.Join(adminRoles, ", "))
}

func (a *API) extractBearerToken(r *http.Request) (string, error) {
	authHeader := r.Header.Get("Authorization")
	matches := bearerRegexp.FindStringSubmatch(authHeader)
	if len(matches) != 2 {
		return "", apierrors.NewHTTPError(http.StatusUnauthorized, apierrors.ErrorCodeNoAuthorization, "This endpoint requires a valid Bearer token")
	}

	return matches[1], nil
}

func parseWithKeyFuncs(p *jwt.Parser, bearer string, keyFuncs []jwt.Keyfunc) (*jwt.Token, error) {
	var firstErr error
	for i, keyFunc := range keyFuncs {
		token, err := p.ParseWithClaims(bearer, &AccessTokenClaims{}, keyFunc)
		if err == nil {
			return token, nil
		}
		if i == 0 {
			firstErr = err
		}
	}
	return nil, firstErr
}

func (a *API) parseJWTClaims(bearer string, r *http.Request) (context.Context, error) {
	ctx := r.Context()
	config := a.config

	p := jwt.NewParser(jwt.WithValidMethods(config.JWT.ValidMethods))
	token, err := parseWithKeyFuncs(p, bearer, config.JWT.KeyFuncs())
	if err != nil {
		return nil, apierrors.NewForbiddenError(apierrors.ErrorCodeBadJWT, "invalid JWT: unable to parse or verify signature, %v", err).WithInternalError(err)
	}
	// A token issued for another resource (the project MCP) is not a session here.
	if claims, ok := token.Claims.(*AccessTokenClaims); !ok || !tokenaud.Accepts(claims.Audience, tokenaud.Want(config.JWT.Aud)) {
		return nil, apierrors.NewForbiddenError(apierrors.ErrorCodeBadJWT, "invalid JWT: the token's audience is not accepted here")
	}

	return withToken(ctx, token), nil
}

func namesSession(claims *AccessTokenClaims) bool {
	return claims.SessionId != "" && claims.SessionId != uuid.Nil.String()
}

func (a *API) maybeLoadUserOrSession(ctx context.Context) (context.Context, error) {
	db := a.db.WithContext(ctx)
	claims := getClaims(ctx)

	if claims == nil {
		return ctx, apierrors.NewForbiddenError(apierrors.ErrorCodeBadJWT, "invalid token: missing claims")
	}

	if claims.Subject == "" {
		return nil, apierrors.NewForbiddenError(apierrors.ErrorCodeBadJWT, "invalid claim: missing sub claim")
	}

	var user *models.User
	if claims.Subject != "" {
		userId, err := uuid.FromString(claims.Subject)
		if err != nil {
			return ctx, apierrors.NewBadRequestError(apierrors.ErrorCodeBadJWT, "invalid claim: sub claim must be a UUID").WithInternalError(err)
		}
		user, err = models.FindUserByID(db, userId)
		if err != nil {
			if models.IsNotFoundError(err) {
				return ctx, apierrors.NewForbiddenError(apierrors.ErrorCodeUserNotFound, "User from sub claim in JWT does not exist")
			}
			return ctx, err
		}
		ctx = withUser(ctx, user)
	}

	var session *models.Session
	if namesSession(claims) {
		sessionId, err := uuid.FromString(claims.SessionId)
		if err != nil {
			return ctx, apierrors.NewForbiddenError(apierrors.ErrorCodeBadJWT, "invalid claim: session_id claim must be a UUID").WithInternalError(err)
		}
		session, err = models.FindSessionByID(db, sessionId, false)
		if err != nil {
			if models.IsNotFoundError(err) {
				return ctx, apierrors.NewForbiddenError(apierrors.ErrorCodeSessionNotFound, "Session from session_id claim in JWT does not exist").WithInternalError(err).WithInternalMessage("session id (%s) doesn't exist", sessionId)
			}
			return ctx, err
		}
		ctx = withSession(ctx, session)
		// Also store in shared context for cross-package access (e.g., oauthserver package)
		ctx = shared.WithSession(ctx, session)
	}
	return ctx, nil
}
