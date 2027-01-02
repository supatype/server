package auth

import (
	"net/http"
	"regexp"
	"time"

	"github.com/rs/cors"
	"github.com/sebest/xff"
	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/apitask"
	"github.com/supatype/server/internal/auth/hibp"
	"github.com/supatype/server/internal/auth/hooks/hookshttp"
	"github.com/supatype/server/internal/auth/hooks/hookspgfunc"
	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	"github.com/supatype/server/internal/auth/mailer"
	"github.com/supatype/server/internal/auth/mailer/templatemailer"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/oauthserver"
	"github.com/supatype/server/internal/auth/provider"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/auth/tokens"
	"github.com/supatype/server/internal/auth/trustedtoken"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/observability"
	"github.com/supatype/server/internal/stff"
	"github.com/supatype/server/internal/utilities"
)

const (
	audHeaderName  = "X-JWT-AUD"
	defaultVersion = "unknown version"
)

var bearerRegexp = regexp.MustCompile(`(?i)^bearer (\S+$)`)

// API is the main REST API
type API struct {
	handler http.Handler
	db      *storage.Connection
	config  *conf.GlobalConfiguration
	version string

	hooksMgr     *v0hooks.Manager
	hibpClient   *hibp.PwnedClient
	oauthServer  *oauthserver.Server
	tokenService *tokens.Service
	mailer       mailer.Mailer
	oidcCache    *provider.OIDCProviderCache
	// trustedTokens checks the tokens of the trusted outside issuers. It is built from the
	// configuration, so a reload builds a new one.
	trustedTokens *trustedtoken.Verifier
	// trustedKeys holds the issuers' fetched key sets. A reload carries it over (WithTrustedSignIn).
	trustedKeys *trustedtoken.KeyCache
	// keyObtainer fetches an integration's connection key at sign-in. Nil when none is wired.
	keyObtainer KeyObtainer
	// issuerSource supplies trusted issuers from integration definitions. Nil when none is wired.
	issuerSource IssuerSource
	// composed is the verifier over the setting's issuers and the definitions' together.
	composed issuerCache

	// overrideTime can be used to override the clock used by handlers. Should only be used in tests!
	overrideTime func() time.Time

	limiterOpts *LimiterOptions

	// samlDev is what dev mode relaxes in SAML.
	samlDev samlDevPolicy
}

func (a *API) GetConfig() *conf.GlobalConfiguration { return a.config }
func (a *API) GetDB() *storage.Connection           { return a.db }
func (a *API) GetTokenService() *tokens.Service     { return a.tokenService }
func (a *API) Mailer() mailer.Mailer                { return a.mailer }

func (a *API) Version() string {
	return a.version
}

func (a *API) Now() time.Time {
	if a.overrideTime != nil {
		return a.overrideTime()
	}

	return time.Now()
}

// The API used to log two "DEPRECATION NOTICE" lines at startup, for
// SUPATYPE_JWT_ADMIN_GROUP_NAME and SUPATYPE_JWT_DEFAULT_GROUP_NAME, saying
// neither was supported and both would be removed soon. Both are supported.
// DefaultGroupName is the role every new user is given at signup and carried in
// every access token; AdminGroupName is the role isAdmin checks for. An operator
// who believed the notice and unset either would change who is an admin, or what
// role a new account gets, and get no warning for the change that actually
// mattered. There is nothing left to notice, so the function is gone.
// NewAPI instantiates a new REST API
func NewAPI(globalConfig *conf.GlobalConfiguration, db *storage.Connection, opt ...Option) *API {
	return NewAPIWithVersion(globalConfig, db, defaultVersion, opt...)
}

// NewAPIWithVersion creates a new REST API using the specified version
func NewAPIWithVersion(globalConfig *conf.GlobalConfiguration, db *storage.Connection, version string, opt ...Option) *API {
	api := &API{
		config:  globalConfig,
		db:      db,
		version: version,
		samlDev: newSAMLDevPolicy(globalConfig),
	}

	api.oidcCache = provider.NewOIDCProviderCache(globalConfig.External.OIDCProviderCacheTTL)

	for _, o := range opt {
		o.apply(api)
	}
	if api.trustedKeys == nil {
		api.trustedKeys = trustedtoken.NewKeyCache(nil, api.Now)
	}
	api.trustedTokens = trustedtoken.NewVerifier(globalConfig.TrustedTokenIssuers, api.trustedKeys, api.Now)
	if api.limiterOpts == nil {
		api.limiterOpts = NewLimiterOptions(globalConfig)
	}
	if api.hooksMgr == nil {
		httpDr := hookshttp.New()
		pgfuncDr := hookspgfunc.New(db)
		api.hooksMgr = v0hooks.NewManager(globalConfig, httpDr, pgfuncDr)
	}

	// Initialize token service if not provided via options
	if api.tokenService == nil {
		api.tokenService = tokens.NewService(globalConfig, api.hooksMgr)
	}
	if api.mailer == nil {
		tc := templatemailer.NewCache()
		api.mailer = templatemailer.FromConfig(globalConfig, tc)
	}
	// Templates saved from Studio live in the database, so a restart or another
	// replica sends the same edit this one saved.
	if tm, ok := api.mailer.(*templatemailer.Mailer); ok && db != nil {
		tm.UseSavedTemplates(mailTemplateStore{db: db})
	}

	// Connect token service to API's time function (supports test overrides)
	api.tokenService.SetTimeFunc(api.Now)

	// Initialize OAuth server (only if enabled)
	if globalConfig.OAuthServer.Enabled {
		api.oauthServer = oauthserver.NewServer(globalConfig, db, api.tokenService)
	}

	if api.config.Password.HIBP.Enabled {
		httpClient := &http.Client{
			// all HIBP API requests should finish quickly to avoid
			// unnecessary slowdowns
			Timeout: 5 * time.Second,
		}

		api.hibpClient = &hibp.PwnedClient{
			UserAgent: api.config.Password.HIBP.UserAgent,
			HTTP:      httpClient,
		}

		if api.config.Password.HIBP.Bloom.Enabled {
			cache := utilities.NewHIBPBloomCache(api.config.Password.HIBP.Bloom.Items, api.config.Password.HIBP.Bloom.FalsePositives)
			api.hibpClient.Cache = cache

			logrus.Infof("Pwned passwords cache is %.2f KB", float64(cache.Cap())/(8*1024.0))
		}
	}

	xffmw, _ := xff.Default()
	logger := observability.NewStructuredLogger(logrus.StandardLogger(), globalConfig)

	r := newRouter()
	r.UseBypass(recoverer)
	r.UseBypass(observability.AddRequestID(globalConfig))
	r.UseBypass(
		// Before xffmw, which rewrites RemoteAddr from X-Forwarded-For for any sender: with a
		// forwarding secret set, the raw peer is all an untrusted request has. Inside the gateway the
		// outer layer has already resolved the request and this passes it through.
		stff.Resolver(stff.Options{
			Security:        &globalConfig.Security,
			RateLimitHeader: globalConfig.RateLimitHeader,
			OnInvalid: func(r *http.Request, err error) {
				log := observability.GetLogEntry(r).Entry
				log.WithField("error", err.Error()).Warn("error processing St-Forwarded-For")
			},
		}),
	)
	r.UseBypass(logger)
	r.UseBypass(xffmw.Handler)
	r.UseBypass(limitRequestBody(1 << 20)) // 1MB

	if globalConfig.API.MaxRequestDuration > 0 {
		r.UseBypass(timeoutMiddleware(globalConfig.API.MaxRequestDuration))
	}

	// request tracing should be added only when tracing or metrics is enabled
	if globalConfig.Tracing.Enabled || globalConfig.Metrics.Enabled {
		r.UseBypass(observability.RequestTracing())
	}

	if globalConfig.DB.CleanupEnabled {
		cleanup := models.NewCleanup(globalConfig)
		r.UseBypass(api.databaseCleanup(cleanup))
	}

	if globalConfig.Mailer.EmailBackgroundSending {
		r.UseBypass(apitask.Middleware)
	}

	r.Get("/health", api.HealthCheck)
	r.Get("/.well-known/jwks.json", api.WellKnownJwks)

	// Both OIDC Discovery and OAuth Authorization Server Metadata use the same unified handler
	// OIDC Discovery is an extension of RFC 8414, so one response satisfies both specs
	r.Get("/.well-known/openid-configuration", api.WellKnownOpenID)
	if globalConfig.OAuthServer.Enabled {
		r.Get("/.well-known/oauth-authorization-server", api.WellKnownOpenID)
	}

	r.Route("/callback", func(r *router) {
		r.Use(api.isValidExternalHost)
		r.Use(api.loadFlowState)

		r.Get("/", api.ExternalProviderCallback)
		r.Post("/", api.ExternalProviderCallback)
	})

	r.Route("/", func(r *router) {

		r.Use(api.isValidExternalHost)

		r.Get("/settings", api.Settings)

		// `/authorize` to initiate OAuth2 authorization flow with the external providers
		// where Supatype Auth is an OAuth2 Client
		r.Get("/authorize", api.ExternalProviderRedirect)

		r.With(api.requireAdminCredentials).Post("/invite", api.Invite)
		r.With(api.verifyCaptcha).Route("/signup", func(r *router) {
			// rate limit per hour
			limitAnonymousSignIns := api.limiterOpts.AnonymousSignIns
			limitSignups := api.limiterOpts.Signups
			r.Post("/", func(w http.ResponseWriter, r *http.Request) error {
				params := &SignupParams{}
				if err := retrieveRequestParams(r, params); err != nil {
					return err
				}
				// Unlike upstream GoTrue, a password, a blank email or a blank phone is
				// not an anonymous sign-in. It is a signup form that lost its email or
				// phone, so it goes to Signup and is refused there instead of creating
				// an anonymous user and dropping what the form sent.
				if params.isAnonymousSignIn() {
					if !api.config.External.AnonymousUsers.Enabled {
						return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeAnonymousProviderDisabled, "Anonymous sign-ins are disabled")
					}
					if _, err := api.limitHandler(limitAnonymousSignIns)(w, r); err != nil {
						return err
					}
					return api.SignupAnonymously(w, r)
				}

				// apply ip-based rate limiting on otps
				if _, err := api.limitHandler(limitSignups)(w, r); err != nil {
					return err
				}
				return api.Signup(w, r)
			})
		})
		r.With(api.limitHandler(api.limiterOpts.Recover)).
			With(api.verifyCaptcha).With(api.requireEmailProvider).Post("/recover", api.Recover)

		r.With(api.limitHandler(api.limiterOpts.Resend)).
			With(api.verifyCaptcha).Post("/resend", api.Resend)

		r.With(api.limitHandler(api.limiterOpts.MagicLink)).
			With(api.verifyCaptcha).Post("/magiclink", api.MagicLink)

		r.With(api.limitHandler(api.limiterOpts.Otp)).
			With(api.verifyCaptcha).Post("/otp", api.Otp)

		// rate limiting applied in handler
		r.With(api.verifyCaptcha).Post("/token", api.Token)

		r.With(api.limitHandler(api.limiterOpts.Verify)).Route("/verify", func(r *router) {
			r.Get("/", api.Verify)
			r.Post("/", api.Verify)
		})

		r.With(api.requireAuthentication).Post("/logout", api.Logout)

		r.With(api.requireAuthentication).Route("/reauthenticate", func(r *router) {
			r.Get("/", api.Reauthenticate)
		})

		// Authentication is set per route here: an OAuth client may read the user but not change
		// anything, so every route below but the read takes requireAuthentication.
		r.Route("/user", func(r *router) {
			r.With(api.requireAuthenticationAllowOAuthClient).Get("/", api.UserGet)
			r.With(api.requireAuthentication).With(api.limitHandler(api.limiterOpts.User)).Put("/", api.UserUpdate)

			r.With(api.requireAuthentication).Route("/identities", func(r *router) {
				r.Use(api.requireManualLinkingEnabled)
				r.Get("/authorize", api.LinkIdentity)
				r.Delete("/{identity_id}", api.DeleteIdentity)
			})

			// Per-user API keys for the app MCP. Anonymous users do not get long lived keys.
			r.With(api.requireAuthentication).Route("/mcp-keys", func(r *router) {
				r.Get("/", api.MCPKeysList)
				r.With(api.requireNotAnonymous).With(api.limitHandler(api.limiterOpts.User)).Post("/", api.MCPKeyCreate)
				r.Delete("/{id}", api.MCPKeyRevoke)
			})

			// OAuth grant management endpoints (only if OAuth server is enabled)
			if globalConfig.OAuthServer.Enabled {
				r.With(api.requireAuthentication).Route("/oauth/grants", func(r *router) {
					r.Get("/", api.oauthServer.UserListOAuthGrants)
					r.Delete("/", api.oauthServer.UserRevokeOAuthGrant)
				})
			}
		})

		r.With(api.requireAuthentication).Route("/factors", func(r *router) {
			r.Use(api.requireNotAnonymous)
			r.Post("/", api.EnrollFactor)
			r.Route("/{factor_id}", func(r *router) {
				r.Use(api.loadFactor)

				r.With(api.limitHandler(api.limiterOpts.FactorVerify)).
					Post("/verify", api.VerifyFactor)
				r.With(api.limitHandler(api.limiterOpts.FactorChallenge)).
					Post("/challenge", api.ChallengeFactor)
				r.Delete("/", api.UnenrollFactor)

			})
		})

		r.Route("/passkeys", func(r *router) {
			r.Use(api.requirePasskeyEnabled)

			// Authentication uses the same per-client limiter as the password sign-in token route.
			r.Route("/authentication", func(r *router) {
				r.With(api.limitHandler(api.limiterOpts.Token)).Post("/options", api.PasskeyAuthenticationOptions)
				r.With(api.limitHandler(api.limiterOpts.Token)).Post("/verify", api.PasskeyAuthenticationVerify)
			})

			r.With(api.requireAuthentication).With(api.requireNotAnonymous).Route("/registration", func(r *router) {
				r.Post("/options", api.PasskeyRegistrationOptions)
				r.Post("/verify", api.PasskeyRegistrationVerify)
			})
		})

		r.Route("/sso", func(r *router) {
			r.Use(api.requireSAMLEnabled)
			r.With(api.limitHandler(api.limiterOpts.SSO)).
				With(api.verifyCaptcha).Post("/", api.SingleSignOn)

			r.Route("/saml", func(r *router) {
				r.Get("/metadata", api.SAMLMetadata)

				r.With(api.limitHandler(api.limiterOpts.SAMLAssertion)).
					Post("/acs", api.SamlAcs)
			})
		})

		r.Route("/admin", func(r *router) {
			r.Use(api.requireAdminCredentials)

			r.Route("/audit", func(r *router) {
				r.Get("/", api.adminAuditLog)
			})

			r.Route("/users", func(r *router) {
				r.Get("/", api.adminUsers)
				r.Post("/", api.adminUserCreate)

				r.Route("/{user_id}", func(r *router) {
					r.Use(api.loadUser)
					r.Route("/factors", func(r *router) {
						r.Get("/", api.adminUserGetFactors)
						r.Route("/{factor_id}", func(r *router) {
							r.Use(api.loadFactor)
							r.Delete("/", api.adminUserDeleteFactor)
							r.Put("/", api.adminUserUpdateFactor)
						})
					})
					r.Get("/sessions", api.adminUserSessions)

					r.Get("/", api.adminUserGet)
					r.Put("/", api.adminUserUpdate)
					r.Delete("/", api.adminUserDelete)
				})
			})

			r.Post("/generate_link", api.adminGenerateLink)

			// Active sessions: Studio's Users view lists them and revokes one.
			r.Route("/sessions", func(r *router) {
				r.Get("/", api.adminSessions)
				r.Delete("/{session_id}", api.adminSessionRevoke)
			})

			// Mail templates: Studio's Authentication, Email templates view.
			// Use Get("/{id}") here (not Route + Get("/")) so `/admin/template/confirmation`
			// matches without a trailing slash (same pattern as /admin/users/{user_id}).
			// The plural segment is the spelling some upstream tooling uses.
			for _, segment := range []string{"/template", "/templates"} {
				r.Route(segment, func(r *router) {
					r.Get("/{template_type}", api.adminMailTemplateGet)
					r.Put("/{template_type}", api.adminMailTemplatePut)
					r.Delete("/{template_type}", api.adminMailTemplateDelete)
				})
			}

			r.Route("/sso", func(r *router) {
				r.Route("/providers", func(r *router) {
					r.Get("/", api.adminSSOProvidersList)
					r.Post("/", api.adminSSOProvidersCreate)

					r.Route("/{idp_id}", func(r *router) {
						r.Use(api.loadSSOProvider)

						r.Get("/", api.adminSSOProvidersGet)
						r.Put("/", api.adminSSOProvidersUpdate)
						r.Delete("/", api.adminSSOProvidersDelete)

						r.Post("/domains/{domain}/verify", api.adminSSODomainVerify)
					})
				})
			})

			// Admin only oauth client management endpoints
			if globalConfig.OAuthServer.Enabled {
				r.Route("/oauth", func(r *router) {
					r.Route("/clients", func(r *router) {
						// Manual client registration
						r.Post("/", api.oauthServer.AdminOAuthServerClientRegister)

						r.Get("/", api.oauthServer.OAuthServerClientList)

						r.Route("/{client_id}", func(r *router) {
							r.Use(api.oauthServer.LoadOAuthServerClient)
							r.Get("/", api.oauthServer.OAuthServerClientGet)
							r.Put("/", api.oauthServer.OAuthServerClientUpdate)
							r.Delete("/", api.oauthServer.OAuthServerClientDelete)
							r.Post("/regenerate_secret", api.oauthServer.OAuthServerClientRegenerateSecret)
						})
					})
				})
			}

			// Custom OAuth/OIDC provider management endpoints
			if globalConfig.CustomOAuth.Enabled {
				r.Route("/custom-providers", func(r *router) {
					// supports both OAuth2 and OIDC via provider_type)
					r.Get("/", api.adminCustomOAuthProvidersList)   // Optional ?type=oauth2 or ?type=oidc filter
					r.Post("/", api.adminCustomOAuthProviderCreate) // provider_type in request body

					r.Route("/{identifier}", func(r *router) {
						r.Get("/", api.adminCustomOAuthProviderGet)
						r.Put("/", api.adminCustomOAuthProviderUpdate)
						r.Delete("/", api.adminCustomOAuthProviderDelete)
					})
				})
			}
		})

		// OAuth Dynamic Client Registration endpoint (public, rate limited)
		if globalConfig.OAuthServer.Enabled {
			r.Route("/oauth", func(r *router) {
				r.With(api.limitHandler(api.limiterOpts.OAuthClientRegister)).
					Post("/clients/register", api.oauthServer.OAuthServerClientDynamicRegister)

				// OAuth Token endpoint (public, with client authentication)
				r.With(api.requireOAuthClientAuth).Post("/token", api.oauthServer.OAuthToken)

				// OIDC UserInfo endpoint (requires user authentication via Bearer token)
				r.With(api.requireAuthenticationAllowOAuthClient).Get("/userinfo", api.oauthServer.OAuthUserInfo)

				// OAuth 2.1 Authorization endpoints
				// `/authorize` to initiate OAuth2 authorization code flow where Supatype Auth is the OAuth2 provider
				r.With(api.limitClientIDMetadataFetch).Get("/authorize", api.oauthServer.OAuthServerAuthorize)

				// The default approval page, a static bundle with its own strict CSP. A project
				// points a resource at it, or at its own page, with AUTHORIZATION_PAGES.
				consentPage := oauthserver.ConsentPageHandler(func() *conf.CaptchaConfiguration { return &api.config.Security.Captcha })
				r.chi.Get("/consent", consentPage.ServeHTTP)
				r.chi.Get("/consent/*", consentPage.ServeHTTP)
				r.With(api.requireAuthentication).Get("/authorizations/{authorization_id}", api.oauthServer.OAuthServerGetAuthorization)
				r.With(api.requireAuthentication).Post("/authorizations/{authorization_id}/consent", api.oauthServer.OAuthServerConsent)

				// A platform control plane answering for a project user it names, server to server
				// (oauthserver/platform_consent.go). Mounted only when this project holds its token.
				if api.oauthServer.PlatformConsentEnabled() {
					r.Route("/platform/authorizations/{authorization_id}", func(r *router) {
						r.Use(api.oauthServer.RequirePlatformConsentToken)
						r.Get("/", api.oauthServer.PlatformGetAuthorization)
						r.Post("/consent", api.oauthServer.PlatformConsent)
					})
				}
			})
		}
	})

	corsHandler := cors.New(cors.Options{
		AllowedMethods:   []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete},
		AllowedHeaders:   globalConfig.CORS.AllAllowedHeaders([]string{"Accept", "Authorization", "Content-Type", "X-Client-IP", "X-Client-Info", audHeaderName, useCookieHeader, APIVersionHeaderName}),
		ExposedHeaders:   []string{"X-Total-Count", "Link", APIVersionHeaderName},
		AllowCredentials: true,
	})

	api.handler = corsHandler.Handler(r)
	return api
}

type HealthCheckResponse struct {
	Version     string `json:"version"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// HealthCheck reports that the auth service is available.
//
// Name and Description are part of the response, so changing them is visible to
// anything that reads /auth/v1/health. They are changed on purpose: the service
// should introduce itself by a name a customer can find in the documentation.
func (a *API) HealthCheck(w http.ResponseWriter, r *http.Request) error {
	return sendJSON(w, http.StatusOK, HealthCheckResponse{
		Version:     a.version,
		Name:        "Supatype Auth",
		Description: "Supatype Auth is a user registration and authentication API",
	})
}

// ServeHTTP implements the http.Handler interface by passing the request along
// to its underlying Handler.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.handler.ServeHTTP(w, r)
}
