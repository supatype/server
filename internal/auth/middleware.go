package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/gofrs/uuid"
	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/grants"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/oauthserver"
	"github.com/supatype/server/internal/auth/shared"
	"github.com/supatype/server/internal/cimd"
	"github.com/supatype/server/internal/observability"
	"github.com/supatype/server/internal/security"
	"github.com/supatype/server/internal/stff"
	"github.com/supatype/server/internal/utilities"

	"github.com/didip/tollbooth/v5"
	"github.com/didip/tollbooth/v5/limiter"
	jwt "github.com/golang-jwt/jwt/v5"
)

type FunctionHooks map[string][]string

type AuthMicroserviceClaims struct {
	jwt.RegisteredClaims
	SiteURL       string        `json:"site_url"`
	InstanceID    string        `json:"id"`
	FunctionHooks FunctionHooks `json:"function_hooks"`
}

func (f *FunctionHooks) UnmarshalJSON(b []byte) error {
	var raw map[string][]string
	err := json.Unmarshal(b, &raw)
	if err == nil {
		*f = FunctionHooks(raw)
		return nil
	}
	// If unmarshaling into map[string][]string fails, try legacy format.
	var legacy map[string]string
	err = json.Unmarshal(b, &legacy)
	if err != nil {
		return err
	}
	if *f == nil {
		*f = make(FunctionHooks)
	}
	for event, hook := range legacy {
		(*f)[event] = []string{hook}
	}
	return nil
}

var emailRateLimitCounter = observability.ObtainMetricCounter("supatype_auth_email_rate_limit_counter", "Number of times an email rate limit has been triggered")

// rateLimitKey is the client address a per-client limit counts against: the St-Forwarded-For
// address when that is on, else the first value of SUPATYPE_RATE_LIMIT_HEADER (the gateway's
// X-Real-IP), else the address of the connection itself. A request without the header used to skip
// the limit entirely, so one that did not come through the gateway, or a server with no header
// configured, was never limited; it now counts against the peer it came from.
func (a *API) rateLimitKey(req *http.Request) string {
	// With a forwarding secret configured the resolver has already decided, and no header on the
	// request is believed unless it came with the secret.
	if addr, ok := stff.DecidedAddress(req); ok {
		return addr
	}

	if stffAddr, ok := stff.GetIPAddress(req); ok {
		return stffAddr
	}

	if limitHeader := a.config.RateLimitHeader; limitHeader != "" {
		// According to RFC 7230 section 3.2.2, multiple headers with the same name are equivalent
		// to a single header with that name where each value is separated by a comma and whitespace,
		// so the first comma-separated value is the one a single-address header carries.
		first, _, _ := strings.Cut(req.Header.Get(limitHeader), ",")
		if key := strings.TrimSpace(first); key != "" {
			return key
		}

		observability.GetLogEntry(req).Entry.WithField("header", limitHeader).
			Warn("request has no value for the rate limiting header, limiting by the connection's address")
	}

	return utilities.RemoteHost(req)
}

func (a *API) performRateLimiting(lmt *limiter.Limiter, req *http.Request) error {
	if err := tollbooth.LimitByKeys(lmt, []string{a.rateLimitKey(req)}); err != nil {
		return apierrors.NewTooManyRequestsError(apierrors.ErrorCodeOverRequestRateLimit, "Request rate limit reached")
	}

	return nil
}

func (a *API) limitHandler(lmt *limiter.Limiter) middlewareHandler {
	return func(w http.ResponseWriter, req *http.Request) (context.Context, error) {
		return req.Context(), a.performRateLimiting(lmt, req)
	}
}

// requireOAuthClientAuth authenticates an OAuth client as middleware
// Requires client_id to be present and validates client credentials
func (a *API) requireOAuthClientAuth(w http.ResponseWriter, r *http.Request) (context.Context, error) {
	ctx := r.Context()

	creds, err := oauthserver.ExtractClientCredentials(r)
	if err != nil {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeInvalidCredentials, "Invalid client credentials: %s", err.Error())
	}

	// If no client credentials provided, continue without client authentication
	if creds.ClientID == "" {
		return ctx, nil
	}

	// client_id is a UUID, or the URL of a metadata document client
	clientUUID, err := oauthserver.ClientRowID(creds.ClientID)
	if err != nil {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeInvalidCredentials, "Invalid client_id format")
	}

	// Validate client credentials
	db := a.db.WithContext(ctx)
	client, err := models.FindOAuthServerClientByID(db, clientUUID)
	if err != nil {
		if models.IsNotFoundError(err) {
			return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeInvalidCredentials, "Invalid client credentials")
		}
		return nil, apierrors.NewInternalServerError("Error validating client credentials").WithInternalError(err)
	}

	// Validate that the auth method used matches the client's registered method
	if err := oauthserver.ValidateClientAuthMethod(client, creds.AuthMethod); err != nil {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeInvalidCredentials, "%s", err.Error())
	}

	// Validate authentication using centralized logic (secret verification)
	if err := oauthserver.ValidateClientAuthentication(client, creds.ClientSecret); err != nil {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeInvalidCredentials, "%s", err.Error())
	}

	// Add authenticated client to context
	ctx = shared.WithOAuthServerClient(ctx, client)
	return ctx, nil
}

func (a *API) requireAdminCredentials(w http.ResponseWriter, req *http.Request) (context.Context, error) {
	t, err := a.extractBearerToken(req)
	if err != nil || t == "" {
		return nil, err
	}

	ctx, err := a.parseJWTClaims(t, req)
	if err != nil {
		return nil, err
	}

	ctx, err = a.requireAdmin(ctx)
	if err != nil {
		return nil, err
	}
	return ctx, a.checkAdminTokenHolder(ctx)
}

// checkAdminTokenHolder holds an admin token to the session and the user it names, so that it stops
// working when they do. A project key names neither, and stands on its signature and role.
func (a *API) checkAdminTokenHolder(ctx context.Context) error {
	claims := getClaims(ctx)
	if _, err := uuid.FromString(claims.Subject); err != nil && !namesSession(claims) {
		return refuseOAuthClient(ctx)
	}
	held, err := a.maybeLoadUserOrSession(ctx)
	if err != nil {
		return err
	}
	if err := refuseBannedUser(getUser(held)); err != nil {
		return err
	}
	if err := refuseOAuthClient(held); err != nil {
		return err
	}
	return a.refuseLapsedSession(getSession(held), getUser(held))
}

// refuseLapsedSession refuses a session that has run past the project's session limits.
func (a *API) refuseLapsedSession(session *models.Session, user *models.User) error {
	if session == nil || user == nil {
		return nil
	}
	limits := models.SessionValidityConfig{
		Timebox:           a.config.Sessions.Timebox,
		InactivityTimeout: a.config.Sessions.InactivityTimeout,
		AllowLowAAL:       a.config.Sessions.AllowLowAAL,
	}
	if session.CheckValidity(limits, a.Now(), nil, user.HighestPossibleAAL()) != models.SessionValid {
		return apierrors.NewForbiddenError(apierrors.ErrorCodeSessionExpired, "Session is no longer valid")
	}
	return nil
}

func (a *API) requireEmailProvider(w http.ResponseWriter, req *http.Request) (context.Context, error) {
	ctx := req.Context()
	config := a.config

	if !config.External.Email.Enabled {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeEmailProviderDisabled, "Email logins are disabled")
	}

	return ctx, nil
}

func (a *API) verifyCaptcha(w http.ResponseWriter, req *http.Request) (context.Context, error) {
	ctx := req.Context()
	config := a.config

	if !config.Security.Captcha.Enabled {
		return ctx, nil
	}
	if _, err := a.requireAdminCredentials(w, req); err == nil {
		// skip captcha validation if authorization header contains an admin role
		return ctx, nil
	}
	if shouldIgnore := isIgnoreCaptchaRoute(req); shouldIgnore {
		return ctx, nil
	}

	body := &security.AuthRequest{}
	if err := retrieveRequestParams(req, body); err != nil {
		return nil, err
	}

	verificationResult, err := security.VerifyRequest(body, utilities.GetIPAddress(req), strings.TrimSpace(config.Security.Captcha.Secret), config.Security.Captcha.Provider)
	if err != nil {
		if errors.Is(err, security.ErrMissingToken) {
			return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeCaptchaFailed, "captcha protection: request disallowed (no captcha_token found)")
		}
		return nil, apierrors.NewInternalServerError("captcha verification process failed").WithInternalError(err)
	}

	if !verificationResult.Success {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeCaptchaFailed, "captcha protection: request disallowed (%s)", strings.Join(verificationResult.ErrorCodes, ", "))
	}

	return ctx, nil
}

func isIgnoreCaptchaRoute(req *http.Request) bool {
	if req.URL.Path != "/token" {
		return false
	}

	grant := utilities.GrantType(req)
	if grants.IsTokenExchange(grant) {
		// The outside issuer's signature is the proof; there is no person to show a challenge to.
		return true
	}

	switch grant {
	case "pkce":
		return true

	case "refresh_token":
		return true

	case "id_token":
		return true

	case "password":
		return false

	case "web3":
		return false
	}

	return false
}

func (a *API) isValidExternalHost(w http.ResponseWriter, req *http.Request) (context.Context, error) {
	ctx := req.Context()
	config := a.config

	xForwardedHost := req.Header.Get("X-Forwarded-Host")
	xForwardedProto := req.Header.Get("X-Forwarded-Proto")
	reqHost := req.URL.Hostname()

	if len(config.Mailer.ExternalHosts) > 0 {
		// this server is configured to accept multiple external hosts, validate the host from the X-Forwarded-Host or Host headers

		hostname := ""
		protocol := "https"

		if xForwardedHost != "" {
			if slices.Contains(config.Mailer.ExternalHosts, xForwardedHost) {
				hostname = xForwardedHost
			}
		} else if reqHost != "" {
			if slices.Contains(config.Mailer.ExternalHosts, reqHost) {
				hostname = reqHost
			}
		}

		if hostname != "" {
			if hostname == "localhost" {
				// allow the use of HTTP only if the accepted hostname was localhost
				if xForwardedProto == "http" || req.URL.Scheme == "http" {
					protocol = "http"
				}
			}

			externalHostURL, err := url.ParseRequestURI(fmt.Sprintf("%s://%s", protocol, hostname))
			if err != nil {
				return ctx, err
			}

			return withExternalHost(ctx, externalHostURL), nil
		}
	}

	if xForwardedHost != "" || reqHost != "" {
		// host has been provided to the request, but it hasn't been
		// added to the allow list, raise a log message
		// on a hosted platform the X-Forwarded-Host and full request
		// URL are likely sanitised before they reach the server

		fields := make(logrus.Fields)

		if xForwardedHost != "" {
			fields["x_forwarded_host"] = xForwardedHost
		}

		if xForwardedProto != "" {
			fields["x_forwarded_proto"] = xForwardedProto
		}

		if reqHost != "" {
			fields["request_url_host"] = reqHost

			if req.URL.Scheme != "" {
				fields["request_url_scheme"] = req.URL.Scheme
			}
		}

		logrus.WithFields(fields).Info("Request received external host in X-Forwarded-Host or Host headers, but the values have not been added to SUPATYPE_MAILER_EXTERNAL_HOSTS and will not be used. To suppress this message add the host, or sanitize the headers before the request reaches Auth.")
	}

	// either the provided external hosts don't match the allow list, or
	// the server is not configured to accept multiple hosts -- use the
	// configured external URL instead

	externalHostURL, err := url.ParseRequestURI(config.API.ExternalURL)
	if err != nil {
		return ctx, err
	}

	return withExternalHost(ctx, externalHostURL), nil
}

func (a *API) requireSAMLEnabled(w http.ResponseWriter, req *http.Request) (context.Context, error) {
	ctx := req.Context()
	if !a.config.SAML.Enabled {
		return nil, apierrors.NewNotFoundError(apierrors.ErrorCodeSAMLProviderDisabled, "SAML 2.0 is disabled")
	}
	return ctx, nil
}

func (a *API) requireManualLinkingEnabled(w http.ResponseWriter, req *http.Request) (context.Context, error) {
	ctx := req.Context()
	if !a.config.Security.ManualLinkingEnabled {
		return nil, apierrors.NewNotFoundError(apierrors.ErrorCodeManualLinkingDisabled, "Manual linking is disabled")
	}
	return ctx, nil
}

func (a *API) requirePasskeyEnabled(w http.ResponseWriter, req *http.Request) (context.Context, error) {
	ctx := req.Context()
	if !a.config.Passkey.Enabled {
		return nil, apierrors.NewNotFoundError(apierrors.ErrorCodePasskeyDisabled, "Passkeys are disabled")
	}
	return ctx, nil
}

func (a *API) databaseCleanup(cleanup models.Cleaner) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wrappedResp := chimiddleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(wrappedResp, r)
			switch r.Method {
			case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
				if (wrappedResp.Status() / 100) != 2 {
					// don't do any cleanups for non-2xx responses
					return
				}
				// continue
			default:
				return
			}

			db := a.db.WithContext(r.Context())
			log := observability.GetLogEntry(r).Entry

			affectedRows, err := cleanup.Clean(db)
			if err != nil {
				log.WithError(err).WithField("affected_rows", affectedRows).Warn("database cleanup failed")
			} else if affectedRows > 0 {
				log.WithField("affected_rows", affectedRows).Debug("cleaned up expired or stale rows")
			}
		})
	}
}

// timeoutResponseWriter is a http.ResponseWriter that queues up a response
// body to be sent if the serving completes before the context has exceeded its
// deadline.
type timeoutResponseWriter struct {
	sync.Mutex

	header      http.Header
	wroteHeader bool
	snapHeader  http.Header // snapshot of the header at the time WriteHeader was called
	statusCode  int
	buf         bytes.Buffer
}

func (t *timeoutResponseWriter) Header() http.Header {
	t.Lock()
	defer t.Unlock()

	return t.header
}

func (t *timeoutResponseWriter) Write(bytes []byte) (int, error) {
	t.Lock()
	defer t.Unlock()

	if !t.wroteHeader {
		t.writeHeaderLocked(http.StatusOK)
	}

	return t.buf.Write(bytes)
}

func (t *timeoutResponseWriter) WriteHeader(statusCode int) {
	t.Lock()
	defer t.Unlock()

	t.writeHeaderLocked(statusCode)
}

func (t *timeoutResponseWriter) writeHeaderLocked(statusCode int) {
	if t.wroteHeader {
		// ignore multiple calls to WriteHeader
		// once WriteHeader has been called once, a snapshot of the header map is taken
		// and saved in snapHeader to be used in finallyWrite
		return
	}

	t.statusCode = statusCode
	t.wroteHeader = true
	t.snapHeader = t.header.Clone()
}

func (t *timeoutResponseWriter) finallyWrite(w http.ResponseWriter) {
	t.Lock()
	defer t.Unlock()

	dst := w.Header()
	for k, vv := range t.snapHeader {
		dst[k] = vv
	}

	if !t.wroteHeader {
		t.statusCode = http.StatusOK
	}

	w.WriteHeader(t.statusCode)
	if _, err := w.Write(t.buf.Bytes()); err != nil {
		logrus.WithError(err).Warn("Write failed")
	}
}

// limitRequestBody wraps the request body with http.MaxBytesReader to prevent
// memory exhaustion from excessively large request bodies (gosec G120).
func limitRequestBody(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil && r.Body != http.NoBody {
				r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func timeoutMiddleware(timeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()

			timeoutWriter := &timeoutResponseWriter{
				header: make(http.Header),
			}

			panicChan := make(chan any, 1)
			serverDone := make(chan struct{})
			go func() {
				defer func() {
					if p := recover(); p != nil {
						panicChan <- p
					}
				}()

				next.ServeHTTP(timeoutWriter, r.WithContext(ctx))
				close(serverDone)
			}()

			select {
			case p := <-panicChan:
				panic(p)

			case <-serverDone:
				timeoutWriter.finallyWrite(w)

			case <-ctx.Done():
				err := ctx.Err()

				if err == context.DeadlineExceeded {
					httpError := &HTTPError{
						HTTPStatus: http.StatusGatewayTimeout,
						ErrorCode:  apierrors.ErrorCodeRequestTimeout,
						Message:    "Processing this request timed out, please retry after a moment.",
					}

					httpError = httpError.WithInternalError(err)

					HandleResponseError(httpError, w, r)
				} else {
					// unrecognized context error, so we should wait for the server to finish
					// and write out the response
					<-serverDone

					timeoutWriter.finallyWrite(w)
				}
			}
		})
	}
}

// limitClientIDMetadataFetch rate limits an authorization request whose client_id is a URL, because
// serving it makes this server fetch that URL. A registered client's request is not limited here.
func (a *API) limitClientIDMetadataFetch(w http.ResponseWriter, r *http.Request) (context.Context, error) {
	if !cimd.IsClientIDURL(r.URL.Query().Get("client_id")) {
		return r.Context(), nil
	}
	return r.Context(), a.performRateLimiting(a.limiterOpts.OAuthClientMetadata, r)
}
