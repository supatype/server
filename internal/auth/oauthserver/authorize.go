package oauthserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/shared"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/observability"
	"github.com/supatype/server/internal/redirecturi"
	"github.com/supatype/server/internal/utilities"
)

// AuthorizeParams represents the parameters for an OAuth authorization request
type AuthorizeParams struct {
	ClientID     string `json:"client_id"`
	RedirectURI  string `json:"redirect_uri"`
	ResponseType string `json:"response_type"`
	Scope        string `json:"scope"`
	State        string `json:"state"`

	// Resource Resource Indicator per RFC8707
	Resource            string `json:"resource"`
	CodeChallenge       string `json:"code_challenge"`
	CodeChallengeMethod string `json:"code_challenge_method"`
	Nonce               string `json:"nonce"` // OIDC nonce parameter
}

// AuthorizationDetailsResponse represents the response for getting authorization details
type AuthorizationDetailsResponse struct {
	AuthorizationID string                `json:"authorization_id"`
	RedirectURI     string                `json:"redirect_uri,omitempty"`
	Client          ClientDetailsResponse `json:"client,omitempty"`
	User            UserDetailsResponse   `json:"user,omitempty"`
	Scope           string                `json:"scope,omitempty"`
	// Scopes is Scope split, so the approval page can list what is being asked for.
	Scopes []string `json:"scopes,omitempty"`
	// Resource is the RFC 8707 resource the token will be issued for, when the request named one.
	Resource string `json:"resource,omitempty"`
}

// ClientDetailsResponse represents client details in authorization response
type ClientDetailsResponse struct {
	// ID is the client_id the client uses: a UUID, or the metadata document URL.
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	URI     string `json:"uri,omitempty"`
	LogoURI string `json:"logo_uri,omitempty"`
	// Verified is true for a client an administrator registered and false for one that registered
	// itself, so the approval page can warn about the second kind.
	Verified bool `json:"verified"`
	// RegistrationType is how the client came to exist: "manual" (an administrator registered it),
	// "dynamic" (it registered itself) or "metadata_document" (its client_id is a URL the server
	// fetched). The approval page marks "dynamic" as unverified, and shows a "metadata_document"
	// client by the host of its ID, which is that URL.
	RegistrationType string `json:"registration_type"`
}

// UserDetailsResponse represents user details in authorization response
type UserDetailsResponse struct {
	ID    string `json:"id,omitempty"`
	Email string `json:"email,omitempty"`
}

// ConsentRequest represents a consent decision request
type ConsentRequest struct {
	Action OAuthServerConsentAction `json:"action"`
	// Scope, space separated, is the scope to grant, for a resource with a scope policy: a subset
	// of what was asked, plus the organisations chosen. Absent grants what was asked, which a
	// resource that takes organisations refuses. A resource with no policy takes no scope here.
	Scope *string `json:"scope,omitempty"`
}

// ConsentResponse represents the response after processing consent
type ConsentResponse struct {
	RedirectURL string `json:"redirect_url,omitempty"`
}

type OAuthServerConsentAction string

const (
	OAuthServerConsentActionApprove OAuthServerConsentAction = "approve"
	OAuthServerConsentActionDeny    OAuthServerConsentAction = "deny"
)

// OAuth2 error codes per RFC 6749
const (
	oAuth2ErrorInvalidRequest = "invalid_request"
	oAuth2ErrorServerError    = "server_error"
	oAuth2ErrorAccessDenied   = "access_denied"
)

// OAuthServerAuthorize handles GET /oauth/authorize
func (s *Server) OAuthServerAuthorize(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	db := s.db.WithContext(ctx)
	config := s.config
	issuer := IssuerFor(config, r)

	query := r.URL.Query()

	params := &AuthorizeParams{
		ClientID:            query.Get("client_id"),
		RedirectURI:         query.Get("redirect_uri"),
		ResponseType:        query.Get("response_type"),
		Scope:               query.Get("scope"),
		State:               query.Get("state"),
		Resource:            query.Get("resource"),
		CodeChallenge:       query.Get("code_challenge"),
		CodeChallengeMethod: query.Get("code_challenge_method"),
		Nonce:               query.Get("nonce"),
	}

	// validate basic required parameters (client_id, redirect_uri)
	// this errors wont be redirected, just returned in the json
	params, err := s.validateBasicAuthorizeParams(params)
	if err != nil {
		return err
	}

	client, err := s.authorizeClient(ctx, params)
	if err != nil {
		return err
	}

	// validate redirect_uri matches client's registered URIs
	if !s.isValidRedirectURI(client, params.RedirectURI) {
		// Invalid redirect_uri should NOT redirect per OAuth2 spec since we can't trust it
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "invalid redirect_uri")
	}

	// From this point on, we have valid client + redirect_uri + all params, so we can redirect errors
	// validate all other parameters - now we can redirect errors
	if err := s.validateRemainingAuthorizeParams(params); err != nil {
		errorCode := oAuth2ErrorInvalidRequest
		var authzErr *authorizeError
		if errors.As(err, &authzErr) {
			errorCode = authzErr.code
		}
		errorRedirectURL := buildErrorRedirectURL(params.RedirectURI, errorCode, err.Error(), params.State, issuer)
		http.Redirect(w, r, errorRedirectURL, http.StatusFound)
		return nil
	}
	if err := checkClientMayUseResource(client, params.Resource, config.OAuthServer.DynamicRegistrationResources); err != nil {
		errorRedirectURL := buildErrorRedirectURL(params.RedirectURI, oAuth2ErrorUnauthorizedClient, err.Error(), params.State, issuer)
		http.Redirect(w, r, errorRedirectURL, http.StatusFound)
		return nil
	}

	// Store authorization request in database (without user initially)
	authorization := models.NewOAuthServerAuthorization(models.NewOAuthServerAuthorizationParams{
		ClientID:            client.ID,
		RedirectURI:         params.RedirectURI,
		Scope:               params.Scope,
		State:               params.State,
		Resource:            params.Resource,
		CodeChallenge:       params.CodeChallenge,
		CodeChallengeMethod: params.CodeChallengeMethod,
		TTL:                 config.OAuthServer.AuthorizationTTL,
		Nonce:               params.Nonce,
		Issuer:              customIssuer(config, issuer),
	})

	if err := models.CreateOAuthServerAuthorization(db, authorization); err != nil {
		// Error creating authorization - redirect with server_error
		errorRedirectURL := buildErrorRedirectURL(params.RedirectURI, oAuth2ErrorServerError, "error creating authorization", params.State, issuer)
		http.Redirect(w, r, errorRedirectURL, http.StatusFound)
		return nil
	}

	observability.LogEntrySetField(r, "authorization_id", authorization.AuthorizationID)
	observability.LogEntrySetField(r, "client_id", client.ID.String())

	// Redirect to authorization path with authorization_id
	if !s.hasAuthorizationPage(params.Resource) {
		// OAuth authorization path not configured - redirect with server_error
		errorRedirectURL := buildErrorRedirectURL(params.RedirectURI, oAuth2ErrorServerError, "oauth authorization path not configured", params.State, issuer)
		http.Redirect(w, r, errorRedirectURL, http.StatusFound)
		return nil
	}

	http.Redirect(w, r, s.authorizationRedirectURL(authorization.AuthorizationID, params.Resource), http.StatusFound)
	return nil
}

// OAuthServerGetAuthorization handles GET /oauth/authorizations/{authorization_id}
func (s *Server) OAuthServerGetAuthorization(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	db := s.db.WithContext(ctx)

	// Validate request origin - the request must come from the site URL as we redirected there at the first place
	if err := s.validateRequestOrigin(r); err != nil {
		return err
	}

	// Get authenticated user
	user := shared.GetUser(ctx)
	if user == nil {
		return apierrors.NewForbiddenError(apierrors.ErrorCodeBadJWT, "authentication required")
	}

	authorizationID := chi.URLParam(r, "authorization_id")
	authorization, err := s.validateAndFindAuthorization(r, db, authorizationID)
	if err != nil {
		return err
	}

	// Set user_id if not already set
	if authorization.UserID == nil {
		// Use transaction to atomically set user and check for auto-approve
		var shouldAutoApprove bool
		var existingConsent *models.OAuthServerConsent

		err := db.Transaction(func(tx *storage.Connection) error {
			if err := authorization.SetUser(tx, user.ID); err != nil {
				return err
			}

			// Check for existing consent and auto-approve if available
			var err error
			existingConsent, err = models.FindActiveOAuthServerConsentByUserAndClient(tx, user.ID, authorization.ClientID)
			if err != nil {
				return err
			}

			// Check if consent covers requested scopes
			if existingConsent != nil && s.consentCoversScopes(existingConsent, authorization.Scope) &&
				mayAutoApprove(s.config.OAuthServer.ResourceScopes, utilities.StringValue(authorization.Resource)) {
				shouldAutoApprove = true
			}

			return nil
		})

		if err != nil {
			return apierrors.NewInternalServerError("error setting user and checking consent").WithInternalError(err)
		}

		// If we should auto-approve, do it now
		if shouldAutoApprove {
			return s.autoApproveAndRedirect(w, r, authorization)
		}
	} else {
		// Authorization already has user_id set, validate ownership
		if err := s.validateAuthorizationOwnership(r, authorization, user); err != nil {
			return err
		}
	}

	// Build response with client and user details
	response := AuthorizationDetailsResponse{
		AuthorizationID: authorization.AuthorizationID,
		RedirectURI:     authorization.RedirectURI,
		Client:          newClientDetails(authorization.Client),
		User: UserDetailsResponse{
			ID:    user.ID.String(),
			Email: user.Email.String(),
		},
		Scope:    authorization.Scope,
		Scopes:   models.ParseScopeString(authorization.Scope),
		Resource: utilities.StringValue(authorization.Resource),
	}

	observability.LogEntrySetField(r, "authorization_id", authorization.AuthorizationID)
	observability.LogEntrySetField(r, "client_id", authorization.Client.ID.String())

	return shared.SendJSON(w, http.StatusOK, response)
}

// OAuthServerConsent handles POST /oauth/authorizations/{authorization_id}/consent
func (s *Server) OAuthServerConsent(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	db := s.db.WithContext(ctx)

	// Validate request origin - the request must come from the site URL as we redirected there at the first place
	if err := s.validateRequestOrigin(r); err != nil {
		return err
	}

	// Get authenticated user
	user := shared.GetUser(ctx)
	if user == nil {
		return apierrors.NewForbiddenError(apierrors.ErrorCodeBadJWT, "authentication required")
	}

	var body ConsentRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeBadJSON, "invalid JSON body")
	}

	if body.Action != OAuthServerConsentActionApprove && body.Action != OAuthServerConsentActionDeny {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "action must be 'approve' or 'deny'")
	}

	// Validate and find authorization outside transaction first
	authorizationID := chi.URLParam(r, "authorization_id")
	observability.LogEntrySetField(r, "authorization_id", authorizationID)
	authorization, err := s.validateAndFindAuthorization(r, db, authorizationID)
	if err != nil {
		return err
	}

	// Ensure authorization belongs to authenticated user
	if err := s.validateAuthorizationOwnership(r, authorization, user); err != nil {
		return err
	}

	// Process consent in transaction
	var redirectURL string
	err = db.Transaction(func(tx *storage.Connection) error {
		// Re-fetch in transaction to ensure consistency
		authorization, err := models.FindOAuthServerAuthorizationByID(tx, authorizationID)
		if err != nil {
			if models.IsNotFoundError(err) {
				return apierrors.NewNotFoundError(apierrors.ErrorCodeOAuthAuthorizationNotFound, "authorization not found")
			}
			return apierrors.NewInternalServerError("error finding authorization").WithInternalError(err)
		}

		// Re-check expiration and status in transaction (state could have changed)
		if authorization.IsExpired() {
			if err := authorization.MarkExpired(tx); err != nil {
				observability.GetLogEntry(r).Entry.WithError(err).Warn("failed to mark authorization as expired")
			}
			return apierrors.NewNotFoundError(apierrors.ErrorCodeOAuthAuthorizationNotFound, "authorization not found")
		}

		if authorization.Status != models.OAuthServerAuthorizationPending {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "authorization request is no longer pending")
		}

		if body.Action == OAuthServerConsentActionApprove {
			// Approve authorization, granting the scope the person chose
			if err := s.applyGrantedScope(tx, authorization, body.Scope); err != nil {
				return err
			}
			if err := authorization.Approve(tx); err != nil {
				return apierrors.NewInternalServerError("error approving authorization").WithInternalError(err)
			}

			// Store consent for future use
			scopes := authorization.GetScopeList()
			consent := models.NewOAuthServerConsent(user.ID, authorization.ClientID, scopes)
			if err := models.UpsertOAuthServerConsent(tx, consent); err != nil {
				return apierrors.NewInternalServerError("error storing consent").WithInternalError(err)
			}

			// Build success redirect URL
			redirectURL = s.buildSuccessRedirectURL(authorization)

			observability.LogEntrySetField(r, "oauth_consent_action", string(OAuthServerConsentActionApprove))

		} else {
			// Deny authorization
			if err := authorization.Deny(tx); err != nil {
				return apierrors.NewInternalServerError("error denying authorization").WithInternalError(err)
			}

			// Build error redirect URL
			// Errors are being returned to the client in the redirect url per OAuth2 spec
			var state string
			if authorization.State != nil {
				state = *authorization.State
			}
			redirectURL = buildErrorRedirectURL(authorization.RedirectURI, oAuth2ErrorAccessDenied, "User denied the request", state, s.issuerOf(authorization))

			observability.LogEntrySetField(r, "oauth_consent_action", string(OAuthServerConsentActionDeny))
		}

		return nil
	})

	if err != nil {
		return err
	}

	// Return redirect URL to frontend
	response := ConsentResponse{
		RedirectURL: redirectURL,
	}

	return shared.SendJSON(w, http.StatusOK, response)
}

// Helper functions

// validateRequestOrigin checks if the request is coming from an authorized origin
func (s *Server) validateRequestOrigin(r *http.Request) error {
	// Check Origin header
	// browsers add this header by default, we can at least prevent some basic cross-origin attacks
	origin := r.Header.Get("Origin")
	if origin == "" {
		// Empty Origin header is ok (e.g., for backend-originated requests or mobile apps)
		return nil
	}

	if s.isAuthorizationPageOrigin(origin) {
		return nil
	}

	if !utilities.IsRedirectURLValid(s.config, origin) {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "unauthorized request origin")
	}

	return nil
}

// validateAndFindAuthorization validates the authorization_id parameter and finds the authorization,
// performing all necessary checks (existence, expiration, status)
func (s *Server) validateAndFindAuthorization(r *http.Request, db *storage.Connection, authorizationID string) (*models.OAuthServerAuthorization, error) {
	if authorizationID == "" {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "authorization_id is required")
	}

	authorization, err := models.FindOAuthServerAuthorizationByID(db, authorizationID)
	if err != nil {
		if models.IsNotFoundError(err) {
			return nil, apierrors.NewNotFoundError(apierrors.ErrorCodeOAuthAuthorizationNotFound, "authorization not found")
		}
		return nil, apierrors.NewInternalServerError("error finding authorization").WithInternalError(err)
	}

	// Check if expired first - no point processing expired authorizations
	if authorization.IsExpired() {
		// Mark as expired in database
		if err := authorization.MarkExpired(db); err != nil {
			observability.GetLogEntry(r).Entry.WithError(err).Warn("failed to mark authorization as expired")
		}
		// returning not found to avoid leaking information about the existence of the authorization
		return nil, apierrors.NewNotFoundError(apierrors.ErrorCodeOAuthAuthorizationNotFound, "authorization not found")
	}

	// Check if still pending
	if authorization.Status != models.OAuthServerAuthorizationPending {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "authorization request cannot be processed")
	}

	if err := s.checkStoredRedirect(authorization); err != nil {
		return nil, err
	}

	return authorization, nil
}

// checkStoredRedirect judges an authorization's redirect address again before it is used, since the
// row may be older than the rule the client is now held to.
func (s *Server) checkStoredRedirect(authorization *models.OAuthServerAuthorization) error {
	if authorization.Client == nil || !s.isValidRedirectURI(authorization.Client, authorization.RedirectURI) {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "invalid redirect_uri")
	}
	return nil
}

// validateAuthorizationOwnership checks if the authorization belongs to the authenticated user
func (s *Server) validateAuthorizationOwnership(r *http.Request, authorization *models.OAuthServerAuthorization, user *models.User) error {
	if authorization.UserID == nil || *authorization.UserID != user.ID {
		observability.GetLogEntry(r).Entry.
			WithField("request_user_id", user.ID).
			WithField("authorization_id", authorization.AuthorizationID).
			Warn("authorization belongs to different user")
		return apierrors.NewNotFoundError(apierrors.ErrorCodeOAuthAuthorizationNotFound, "authorization not found")
	}
	return nil
}

// validateBasicAuthorizeParams validates only client_id and redirect_uri (needed before we can redirect errors)
func (s *Server) validateBasicAuthorizeParams(params *AuthorizeParams) (*AuthorizeParams, error) {
	if params.ClientID == "" {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "client_id is required")
	}
	if params.RedirectURI == "" {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "redirect_uri is required")
	}

	return params, nil
}

// validateRemainingAuthorizeParams validates all other parameters (can redirect errors since we have valid client + redirect_uri)
func (s *Server) validateRemainingAuthorizeParams(params *AuthorizeParams) error {
	if params.ResponseType == "" {
		params.ResponseType = models.OAuthServerResponseTypeCode.String()
	}
	// OAuth 2.1 only supports "code" response type
	if params.ResponseType != models.OAuthServerResponseTypeCode.String() {
		return errors.New("only response_type=code is supported")
	}

	// Resolve the scope: the default when none was asked, then validate it
	scope, err := resolveAuthorizeScope(&s.config.OAuthServer, params.Scope, params.Resource)
	if err != nil {
		return err
	}
	params.Scope = scope
	if err := checkOpenIDSigning(params.Scope, &s.config.JWT); err != nil {
		return err
	}

	// Resource parameter validation (per RFC 8707)
	if err := s.validateResourceParam(params.Resource); err != nil {
		return err
	}
	if err := checkResource(params.Resource, s.config.JWT.Aud, &s.config.OAuthServer); err != nil {
		return err
	}
	if err := checkAppResourceHost(params.Resource, s.config.OAuthServer.AllowedResources, s.config.API.ExternalURL); err != nil {
		return err
	}

	// PKCE validation
	if err := s.validatePKCEParams(params.CodeChallengeMethod, params.CodeChallenge); err != nil {
		return err
	}
	if err := checkResourcePKCE(params.Resource, params.CodeChallengeMethod); err != nil {
		return err
	}

	return nil
}

func (s *Server) validatePKCEParams(codeChallengeMethod, codeChallenge string) error {
	// PKCE is mandatory for the authorization code flow OAuth2.1
	// Both code_challenge and code_challenge_method must be provided together
	if codeChallenge == "" || codeChallengeMethod == "" {
		return errors.New("PKCE flow requires both code_challenge and code_challenge_method")
	}

	// Validate code challenge method (case-insensitive)
	if strings.ToLower(codeChallengeMethod) != "s256" && strings.ToLower(codeChallengeMethod) != "plain" {
		return errors.New("code_challenge_method must be 'S256' or 'plain'")
	}

	// Validate code challenge format and length (per OAuth2 spec)
	if len(codeChallenge) < 43 || len(codeChallenge) > 128 {
		return errors.New("code_challenge must be between 43 and 128 characters")
	}

	return nil
}

// validateResourceParam validates the resource parameter per RFC 8707
func (s *Server) validateResourceParam(resource string) error {
	// Resource parameter is optional
	if resource == "" {
		return nil
	}

	// Parse URL to validate it's an absolute URI
	parsedURL, err := url.Parse(resource)
	if err != nil {
		return errors.New("resource must be a valid URI")
	}

	// Must be an absolute URI (have scheme)
	if !parsedURL.IsAbs() {
		return errors.New("resource must be an absolute URI")
	}

	// Must not include a fragment component
	if parsedURL.Fragment != "" {
		return errors.New("resource must not include a fragment component")
	}

	// Should not include a query component
	if parsedURL.RawQuery != "" {
		return errors.New("resource must not include a query component")
	}

	return nil
}

func (s *Server) isValidRedirectURI(client *models.OAuthServerClient, redirectURI string) bool {
	for _, registeredURI := range client.GetRedirectURIs() {
		// Exact match, with the loopback any-port allowance RFC 8252 section 7.3 requires.
		if redirecturi.Matches(registeredURI, redirectURI) {
			return true
		}
	}
	return false
}

func (s *Server) consentCoversScopes(consent *models.OAuthServerConsent, requestedScope string) bool {
	if consent.IsRevoked() {
		return false
	}

	requestedScopes := models.ParseScopeString(requestedScope)
	return consent.HasAllScopes(requestedScopes)
}

func (s *Server) autoApproveAndRedirect(w http.ResponseWriter, r *http.Request, authorization *models.OAuthServerAuthorization) error {
	ctx := r.Context()
	db := s.db.WithContext(ctx)

	// Approve the authorization in a transaction
	err := db.Transaction(func(tx *storage.Connection) error {
		return authorization.Approve(tx)
	})

	if err != nil {
		return apierrors.NewInternalServerError("Error auto-approving authorization").WithInternalError(err)
	}

	observability.LogEntrySetField(r, "authorization_id", authorization.AuthorizationID)
	observability.LogEntrySetField(r, "auto_approved", true)

	// Return JSON with redirect URL (same format as consent endpoint)
	redirectURL := s.buildSuccessRedirectURL(authorization)
	response := ConsentResponse{
		RedirectURL: redirectURL,
	}

	return shared.SendJSON(w, http.StatusOK, response)
}

func (s *Server) buildSuccessRedirectURL(authorization *models.OAuthServerAuthorization) string {
	u, _ := url.Parse(authorization.RedirectURI)
	q := u.Query()
	if authorization.AuthorizationCode != nil {
		q.Set("code", *authorization.AuthorizationCode)
	}
	if authorization.State != nil && *authorization.State != "" {
		q.Set("state", *authorization.State)
	}
	setIssuer(q, s.issuerOf(authorization))
	u.RawQuery = q.Encode()
	return u.String()
}

// buildErrorRedirectURL builds an error redirect URL with the given parameters
func buildErrorRedirectURL(redirectURI, errorCode, errorDescription, state, issuer string) string {
	u, _ := url.Parse(redirectURI)
	q := u.Query()
	q.Set("error", errorCode)
	q.Set("error_description", errorDescription)
	if state != "" {
		q.Set("state", state)
	}
	setIssuer(q, issuer)
	u.RawQuery = q.Encode()
	return u.String()
}

// setIssuer adds the iss parameter RFC 9207 asks of every authorization response redirected to a client:
// the issuer that made it, the same value as the metadata issuer the client read. Nothing is added when
// there is no issuer.
func setIssuer(q url.Values, issuer string) {
	if issuer != "" {
		q.Set("iss", issuer)
	}
}

// authorizationRedirectURL is where the user is sent to sign in and approve an authorization for
// resource. The resource's own page is used when one is configured, else AuthorizationPath. An
// absolute page is used as is, a relative one is joined onto SITE_URL.
func (s *Server) authorizationRedirectURL(authorizationID, resource string) string {
	page, _ := s.authorizationPageFor(resource)
	if u, ok := absoluteHTTPPage(page); ok {
		q := u.Query()
		q.Set("authorization_id", authorizationID)
		u.RawQuery = q.Encode()
		return u.String()
	}
	baseURL := s.buildAuthorizationURL(s.config.SiteURL, page)
	return fmt.Sprintf("%s?authorization_id=%s", baseURL, authorizationID)
}

// isAuthorizationPageOrigin reports whether origin is exactly the scheme, host and port of an
// absolute authorization page, the fallback or any resource's own, which are the origins besides
// the site that the pages' requests come from.
func (s *Server) isAuthorizationPageOrigin(origin string) bool {
	pages := []string{s.config.OAuthServer.AuthorizationPath}
	for _, page := range s.config.OAuthServer.AuthorizationPages {
		pages = append(pages, page)
	}
	for _, page := range pages {
		if u, ok := absoluteHTTPPage(page); ok && strings.EqualFold(origin, u.Scheme+"://"+u.Host) {
			return true
		}
	}
	return false
}

// buildAuthorizationURL safely joins a base URL with a path, handling slashes correctly
func (s *Server) buildAuthorizationURL(baseURL, pathToJoin string) string {
	// Trim trailing slash from baseURL
	baseURL = strings.TrimRight(baseURL, "/")

	// Ensure pathToJoin starts with a slash
	if !strings.HasPrefix(pathToJoin, "/") {
		pathToJoin = "/" + pathToJoin
	}

	return baseURL + pathToJoin
}
