package conf

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"time"

	"github.com/gobwas/glob"
	"github.com/golang-jwt/jwt/v5"
	"github.com/joho/godotenv"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"gopkg.in/gomail.v2"

	"github.com/supatype/server/internal/cimd"
	"github.com/supatype/server/internal/envparse"
)

const defaultMinPasswordLength int = 6
const defaultChallengeExpiryDuration float64 = 300
const defaultFactorExpiryDuration time.Duration = 300 * time.Second
const defaultFlowStateExpiryDuration time.Duration = 300 * time.Second

// See: https://www.postgresql.org/docs/7.0/syntax525.htm
var postgresNamesRegexp = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)

// See: https://github.com/standard-webhooks/standard-webhooks/blob/main/spec/standard-webhooks.md
// We use 4 * Math.ceil(n/3) to obtain unpadded length in base 64
// So this 4 * Math.ceil(24/3) = 32 and 4 * Math.ceil(64/3) = 88 for symmetric secrets
// Since Ed25519 key is 32 bytes so we have 4 * Math.ceil(32/3) = 44
var symmetricSecretFormat = regexp.MustCompile(`^v1,whsec_[A-Za-z0-9+/=]{32,88}`)
var asymmetricSecretFormat = regexp.MustCompile(`^v1a,whpk_[A-Za-z0-9+/=]{44,}:whsk_[A-Za-z0-9+/=]{44,}$`)

// Time is used to represent timestamps in the configuration, as envconfig has
// trouble parsing empty strings, due to time.Time.UnmarshalText().
type Time struct {
	time.Time
}

func (t *Time) UnmarshalText(text []byte) error {
	trimed := bytes.TrimSpace(text)

	if len(trimed) < 1 {
		t.Time = time.Time{}
	} else {
		if err := t.Time.UnmarshalText(trimed); err != nil {
			return err
		}
	}

	return nil
}

// OAuthProviderConfiguration holds all config related to external account providers.
type OAuthProviderConfiguration struct {
	ClientID      []string `json:"client_id" split_words:"true"`
	Secret        string   `json:"secret"`
	RedirectURI   string   `json:"redirect_uri" split_words:"true"`
	URL           string   `json:"url"`
	ApiURL        string   `json:"api_url" split_words:"true"`
	Enabled       bool     `json:"enabled"`
	EmailOptional bool     `json:"email_optional" split_words:"true"`
	// SkipNonceCheck bypasses nonce verification during OIDC token validation.
	// Note: Nonce verification helps prevent replay attacks; only disable when necessary.
	SkipNonceCheck bool `json:"skip_nonce_check" split_words:"true"`
}

// OAuthServerConfiguration holds OAuth server configuration
type OAuthServerConfiguration struct {
	Enabled                  bool          `json:"enabled" default:"false"`
	AllowDynamicRegistration bool          `json:"allow_dynamic_registration" split_words:"true"`
	AuthorizationPath        string        `json:"authorization_path" split_words:"true"`
	AuthorizationTTL         time.Duration `json:"authorization_ttl" split_words:"true" default:"10m"`
	// AllowedResources lists the RFC 8707 resource URIs the authorize endpoint accepts. Empty accepts
	// any absolute URI. Set via SUPATYPE_OAUTH_SERVER_ALLOWED_RESOURCES, comma separated.
	AllowedResources []string `json:"allowed_resources" split_words:"true"`
	// AuthorizationPages sends each listed resource to its own approval page. A resource that is
	// not listed uses AuthorizationPath. Set via SUPATYPE_OAUTH_SERVER_AUTHORIZATION_PAGES, comma
	// separated resource=url pairs.
	AuthorizationPages ResourcePages `json:"authorization_pages" split_words:"true"`
	// DynamicRegistrationResources lists resources for which dynamic client registration is
	// refused, and for which a self-registered client is refused at authorize. Set via
	// SUPATYPE_OAUTH_SERVER_DYNAMIC_REGISTRATION_RESOURCES, comma separated.
	DynamicRegistrationResources []string `json:"dynamic_registration_resources" split_words:"true"`
	// ResourceScopes gives a resource its own scope policy: the scopes it accepts at authorize, and
	// whether the person picks organisations at consent. A resource that is not listed is unaffected.
	// Set via SUPATYPE_OAUTH_SERVER_RESOURCE_SCOPES, comma separated resource=scope|scope pairs, where
	// org:* in a list means the resource takes organisation scopes. Each resource must also be in
	// AllowedResources when that list is set.
	ResourceScopes ResourceScopes `json:"resource_scopes" split_words:"true"`
	// PlatformConsentToken lets a platform control plane approve or deny an authorization for a
	// named project user, server to server (Cloud's consent page). Empty leaves those routes
	// unmounted. Set via SUPATYPE_OAUTH_SERVER_PLATFORM_CONSENT_TOKEN; never serialised.
	PlatformConsentToken string `json:"-" split_words:"true"`
	// Placeholder for now, for (near) future extensibility
	DefaultScope string `json:"default_scope" split_words:"true" default:"email"`
}

// Validate refuses a resource scope policy that cannot hold. With no allow-list any resource is
// accepted, so a policy would fail open for every resource it does not name. With one, a policy for a
// resource the authorize endpoint would refuse anyway is a misspelling that leaves it silently unused.
func (c *OAuthServerConfiguration) Validate() error {
	if len(c.ResourceScopes) == 0 {
		return nil
	}
	if len(c.AllowedResources) == 0 {
		return errors.New("SUPATYPE_OAUTH_SERVER_RESOURCE_SCOPES needs SUPATYPE_OAUTH_SERVER_ALLOWED_RESOURCES: without an allow-list any other resource would be issued tokens with no scope policy")
	}
	allowed := map[string]bool{}
	for _, r := range c.AllowedResources {
		allowed[strings.TrimSpace(r)] = true
	}
	for resource := range c.ResourceScopes {
		if !allowed[resource] {
			return fmt.Errorf("SUPATYPE_OAUTH_SERVER_RESOURCE_SCOPES names %q, which is not in SUPATYPE_OAUTH_SERVER_ALLOWED_RESOURCES", resource)
		}
	}
	return nil
}

type AnonymousProviderConfiguration struct {
	Enabled bool `json:"enabled" default:"false"`
}

// CustomOAuthConfiguration holds configuration for custom OAuth and OIDC providers
type CustomOAuthConfiguration struct {
	Enabled      bool `json:"enabled" split_words:"true" default:"false"`
	MaxProviders int  `json:"max_providers" split_words:"true" default:"0"`
}

type EmailProviderConfiguration struct {
	Enabled bool `json:"enabled" default:"true"`

	AuthorizedAddresses []string `json:"authorized_addresses" split_words:"true"`

	MagicLinkEnabled bool `json:"magic_link_enabled" default:"true" split_words:"true"`
}

type DBAdvisorConfiguration struct {
	Enabled             bool          `json:"enabled" default:"true"`
	SamplingInterval    time.Duration `json:"sampling_interval" split_words:"true" default:"200ms"`
	ObservationInterval time.Duration `json:"observation_interval" split_words:"true" default:"20s"`
}

// DBConfiguration holds all the database related configuration.
type DBConfiguration struct {
	Driver string `json:"driver" required:"true"`
	URL    string `json:"url" envconfig:"DATABASE_URL" required:"true"`
	// Namespace is the schema the auth tables live in.
	//
	// The explicit envconfig tag is gone deliberately. With it, the derived name
	// was SUPATYPE_DB_DB_NAMESPACE, and deployments had been setting
	// SUPATYPE_DB_NAMESPACE instead, which nothing read. It worked only because
	// the value they wanted is the default.
	Namespace string `json:"namespace" default:"auth"`

	// Percentage of DB conns the auth server may use in
	// integer form i.e.: [1, 100] -> [1%, 100%]
	ConnPercentage int `json:"conn_percentage" split_words:"true"`

	// MaxPoolSize defaults to 0 (unlimited). MaxIdlePoolSize follows it when unset, and a
	// negative value keeps no idle connections. ConnMaxIdleTime defaults to five minutes.
	MaxPoolSize       int           `json:"max_pool_size" split_words:"true"`
	MaxIdlePoolSize   int           `json:"max_idle_pool_size" split_words:"true"`
	ConnMaxLifetime   time.Duration `json:"conn_max_lifetime,omitempty" split_words:"true"`
	ConnMaxIdleTime   time.Duration `json:"conn_max_idle_time,omitempty" split_words:"true"`
	HealthCheckPeriod time.Duration `json:"health_check_period" split_words:"true"`
	MigrationsPath    string        `json:"migrations_path" split_words:"true" default:"./migrations"`
	CleanupEnabled    bool          `json:"cleanup_enabled" split_words:"true" default:"false"`

	Advisor DBAdvisorConfiguration `json:"advisor"`
}

func (c *DBConfiguration) Validate() error {
	c.ConnPercentage = min(max(c.ConnPercentage, 0), 100)
	if reason := badNamespace(c.Namespace); reason != "" {
		return fmt.Errorf("SUPATYPE_DB_NAMESPACE %q %s: the migrations name it unquoted "+
			"(CREATE SCHEMA %s, %s.users), so it must be a name Postgres takes bare and reads "+
			"the same way the connection's search_path does", c.Namespace, reason, c.Namespace, c.Namespace)
	}
	return nil
}

// dbNamespacePattern is a lower-case identifier within Postgres's 63-byte limit.
var dbNamespacePattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// badNamespace says why a namespace cannot be used, or returns "" when it can.
func badNamespace(ns string) string {
	if !dbNamespacePattern.MatchString(ns) {
		return "is not a plain lower-case identifier (a letter or underscore, then letters, " +
			"digits or underscores, at most 63)"
	}
	if _, reserved := reservedSQLKeywords[ns]; reserved {
		return "is a reserved SQL keyword"
	}
	if strings.HasPrefix(ns, "pg_") {
		return "starts with pg_, which Postgres keeps for system schemas"
	}
	return ""
}

// DefaultOAuthAccessTokenExp is the default lifetime, in seconds, of an access token issued
// through the OAuth server for a resource.
const DefaultOAuthAccessTokenExp = 600

// JWTConfiguration holds all the JWT related configuration.
type JWTConfiguration struct {
	Secret string `json:"secret" required:"true"`
	// SecretPrevious is the shared secret Secret replaced, as "<unix expiry>:<secret>" (jwtsecret). Until the
	// expiry a token signed with it still verifies (KeyFuncs); nothing is signed with it.
	SecretPrevious string `json:"-" split_words:"true"`
	Exp            int    `json:"exp"`
	// OAuthExp is the lifetime in seconds of an access token issued through the OAuth
	// server for a resource (an MCP sign-in). Such a token is also a valid user token
	// on the project API, so it is kept short and refreshed. Zero means 600.
	OAuthExp         int            `json:"oauth_exp" envconfig:"OAUTH_EXP"`
	Aud              string         `json:"aud"`
	AdminGroupName   string         `json:"admin_group_name" split_words:"true"`
	AdminRoles       []string       `json:"admin_roles" split_words:"true"`
	DefaultGroupName string         `json:"default_group_name" split_words:"true"`
	Issuer           string         `json:"issuer"`
	KeyID            string         `json:"key_id" split_words:"true"`
	Keys             JwtKeysDecoder `json:"keys"`
	ValidMethods     []string       `json:"-" split_words:"true"`
}

type MFAFactorTypeConfiguration struct {
	EnrollEnabled bool `json:"enroll_enabled" split_words:"true" default:"false"`
	VerifyEnabled bool `json:"verify_enabled" split_words:"true" default:"false"`
}

type TOTPFactorTypeConfiguration struct {
	EnrollEnabled bool `json:"enroll_enabled" split_words:"true" default:"true"`
	VerifyEnabled bool `json:"verify_enabled" split_words:"true" default:"true"`
}

type PhoneFactorTypeConfiguration struct {
	// Default to false in order to ensure Phone MFA is opt-in
	MFAFactorTypeConfiguration
	OtpLength    int                `json:"otp_length" split_words:"true"`
	SMSTemplate  *template.Template `json:"-"`
	MaxFrequency time.Duration      `json:"max_frequency" split_words:"true"`
	Template     string             `json:"template"`
}

// MFAConfiguration holds all the MFA related Configuration
type MFAConfiguration struct {
	ChallengeExpiryDuration     float64                      `json:"challenge_expiry_duration" default:"300" split_words:"true"`
	FactorExpiryDuration        time.Duration                `json:"factor_expiry_duration" default:"300s" split_words:"true"`
	RateLimitChallengeAndVerify float64                      `split_words:"true" default:"15"`
	MaxEnrolledFactors          float64                      `split_words:"true" default:"10"`
	MaxVerifiedFactors          int                          `split_words:"true" default:"10"`
	Phone                       PhoneFactorTypeConfiguration `split_words:"true"`
	TOTP                        TOTPFactorTypeConfiguration  `split_words:"true"`
	WebAuthn                    MFAFactorTypeConfiguration   `split_words:"true"`
}

type WebAuthnConfiguration struct {
	RPID                    string        `json:"rp_id" envconfig:"RP_ID"`
	RPDisplayName           string        `json:"rp_display_name" split_words:"true"`
	RPOrigins               []string      `json:"rp_origins" split_words:"true"`
	ChallengeExpiryDuration time.Duration `json:"challenge_expiry_duration" split_words:"true" default:"5m"`
}

func (w *WebAuthnConfiguration) Validate() error {
	if w.RPID == "" {
		return errors.New("conf: SUPATYPE_WEBAUTHN_RP_ID is required when passkeys are enabled")
	}

	if w.RPDisplayName == "" {
		return errors.New("conf: SUPATYPE_WEBAUTHN_RP_DISPLAY_NAME is required when passkeys are enabled")
	}

	if len(w.RPOrigins) == 0 {
		return errors.New("conf: SUPATYPE_WEBAUTHN_RP_ORIGINS is required when passkeys are enabled")
	}

	for _, origin := range w.RPOrigins {
		u, err := url.Parse(origin)
		if err != nil {
			return fmt.Errorf("conf: invalid WebAuthn RP origin %q: %w", origin, err)
		}

		if u.Scheme == "http" {
			host := u.Hostname()
			if host != "localhost" && host != "127.0.0.1" {
				return fmt.Errorf("conf: WebAuthn RP origin %q must use HTTPS (http is only allowed for localhost/127.0.0.1)", origin)
			}
		} else if u.Scheme != "https" {
			return fmt.Errorf("conf: WebAuthn RP origin %q must use HTTPS", origin)
		}
	}

	return nil
}

type PasskeyConfiguration struct {
	Enabled            bool `json:"enabled" default:"false"`
	MaxPasskeysPerUser int  `json:"max_passkeys_per_user" split_words:"true" default:"10"`
}

type APIConfiguration struct {
	Host            string
	Port            string `envconfig:"PORT" default:"8081"`
	Endpoint        string
	RequestIDHeader string `envconfig:"REQUEST_ID_HEADER"`
	// ExternalURL is the public address this API answers on.
	//
	// The explicit tag is gone for the same reason as DB.Namespace: with it, the
	// derived name was SUPATYPE_API_API_EXTERNAL_URL, and callers were setting
	// two spellings, only one of which was read.
	ExternalURL        string        `json:"external_url" split_words:"true" required:"true"`
	MaxRequestDuration time.Duration `json:"max_request_duration" split_words:"true" default:"10s"`
}

func (a *APIConfiguration) Validate() error {
	_, err := url.ParseRequestURI(a.ExternalURL)
	if err != nil {
		return err
	}

	return nil
}

type SessionsConfiguration struct {
	Timebox           *time.Duration `json:"timebox,omitempty"`
	InactivityTimeout *time.Duration `json:"inactivity_timeout,omitempty" split_words:"true"`
	AllowLowAAL       *time.Duration `json:"allow_low_aal,omitempty" split_words:"true"`

	SinglePerUser bool     `json:"single_per_user" split_words:"true"`
	Tags          []string `json:"tags,omitempty"`
}

func (c *SessionsConfiguration) Validate() error {
	if c.Timebox != nil && *c.Timebox <= time.Duration(0) {
		return fmt.Errorf("conf: session timebox duration must be positive when set, was %v", (*c.Timebox).String())
	}

	if c.InactivityTimeout != nil && *c.InactivityTimeout <= time.Duration(0) {
		return fmt.Errorf("conf: session inactivity timeout duration must be positive when set, was %v", (*c.InactivityTimeout).String())
	}

	if c.AllowLowAAL != nil && *c.AllowLowAAL <= time.Duration(0) {
		return fmt.Errorf("conf: session allow low AAL duration must be positive when set, was %v", (*c.AllowLowAAL).String())
	}

	return nil
}

type PasswordRequiredCharacters []string

func (v *PasswordRequiredCharacters) Decode(value string) error {
	parts := strings.Split(value, ":")

	for i := 0; i < len(parts)-1; i += 1 {
		part := parts[i]

		if part == "" {
			continue
		}

		// part ended in escape character, so it should be joined with the next one
		if part[len(part)-1] == '\\' {
			parts[i] = part[0:len(part)-1] + ":" + parts[i+1]
			parts[i+1] = ""
			continue
		}
	}

	for _, part := range parts {
		if part != "" {
			*v = append(*v, part)
		}
	}

	return nil
}

// HIBPBloomConfiguration configures a bloom cache for pwned passwords. Use
// this tool to gauge the Items and FalsePositives values:
// https://hur.st/bloomfilter
type HIBPBloomConfiguration struct {
	Enabled        bool    `json:"enabled"`
	Items          uint    `json:"items" default:"100000"`
	FalsePositives float64 `json:"false_positives" split_words:"true" default:"0.0000099"`
}

type HIBPConfiguration struct {
	Enabled    bool `json:"enabled"`
	FailClosed bool `json:"fail_closed" split_words:"true"`

	UserAgent string `json:"user_agent" split_words:"true" default:"https://github.com/supatype/server"`

	Bloom HIBPBloomConfiguration `json:"bloom"`
}

type PasswordConfiguration struct {
	MinLength int `json:"min_length" split_words:"true"`

	RequiredCharacters PasswordRequiredCharacters `json:"required_characters" split_words:"true"`

	HIBP HIBPConfiguration `json:"hibp"`
}

type AuditLogConfiguration struct {
	DisablePostgres bool `split_words:"true" default:"false"`
}

type ExperimentalConfiguration struct {
	// Names of providers (e.g. "google") which have their own identity
	// linking domain, meaning that the ones listed here _will not
	// participate_ in email similarity linking with other accounts.
	ProvidersWithOwnLinkingDomain []string `split_words:"true"`
}

// ReloadingConfiguration holds the configuration values for runtime
// configuration reloads. These are startup configuration values meaning
// they do not react to live config reloads.
//
// IMPORTANT:
// * You must provide the --config-dir flag for these settings to take effect.
// * These config values are for startup, they remain static through reloads.
type ReloadingConfiguration struct {

	// If notify reloading is enabled the auth server will attempt to use the
	// filesystems notification support to watch for config updates.
	NotifyEnabled bool `json:"notify_enabled" split_words:"true" default:"true"`

	// When notify reloading fails, fallback to filesystem polling if this
	// setting is enabled.
	PollerEnabled bool `json:"poller_enabled" split_words:"false" default:"false"`

	// This determines how often to poll the filesystem when notify is disabled.
	PollerInterval time.Duration `json:"poller_interval" split_words:"true" default:"10s"`

	// If signal reloading is enabled the auth server will listen for the
	// given SignalNumber and reload the config when received. This may be
	// used to configure `systemd reload` support, by default the SIGUSR1 linux
	// signal number of 10 is used.
	SignalEnabled bool `json:"signal_enabled" split_words:"true" default:"false"`
	SignalNumber  int  `json:"signal_number" split_words:"true" default:"10"`

	// When at least one reloader is enabled this flag determines how much idle
	// time must pass before triggering a reload. This ensures a single
	// auth server config reload operation during a burst of config updates.
	GracePeriodInterval time.Duration `json:"grace_period_interval" split_words:"true" default:"5s"`
}

// GlobalConfiguration holds all the configuration that applies to all instances.
type GlobalConfiguration struct {
	API           APIConfiguration
	DB            DBConfiguration
	External      ProviderConfiguration
	CustomOAuth   CustomOAuthConfiguration `envconfig:"CUSTOM_OAUTH"`
	OAuthServer   OAuthServerConfiguration `envconfig:"OAUTH_SERVER"`
	Logging       LoggingConfig            `envconfig:"LOG"`
	Profiler      ProfilerConfig           `envconfig:"PROFILER"`
	OperatorToken string                   `split_words:"true" required:"false"`
	Tracing       TracingConfig
	Metrics       MetricsConfig
	SMTP          SMTPConfiguration
	AuditLog      AuditLogConfiguration `split_words:"true"`

	// InternalHTTPTimeout bounds outbound calls to identity and SMS providers.
	// Same story as the captcha timeout: it used to be read in a package init.
	InternalHTTPTimeout time.Duration `split_words:"true" default:"10s"`

	// Mode is SUPATYPE_MODE, the same variable the gateway reads. The auth
	// service only asks whether it is "dev", and unset is not dev here: what
	// hangs off it (the console mailer logging live sign-in links) must be
	// asked for.
	Mode string

	RateLimitHeader                     string  `split_words:"true"`
	RateLimitEmailSent                  Rate    `split_words:"true" default:"30"`
	RateLimitSmsSent                    Rate    `split_words:"true" default:"30"`
	RateLimitVerify                     float64 `split_words:"true" default:"30"`
	RateLimitTokenRefresh               float64 `split_words:"true" default:"150"`
	RateLimitSso                        float64 `split_words:"true" default:"30"`
	RateLimitAnonymousUsers             float64 `split_words:"true" default:"30"`
	RateLimitOtp                        float64 `split_words:"true" default:"30"`
	RateLimitWeb3                       float64 `split_words:"true" default:"30"`
	RateLimitOAuthDynamicClientRegister float64 `split_words:"true" default:"10"`

	SiteURL         string   `json:"site_url" split_words:"true" required:"true"`
	URIAllowList    []string `json:"uri_allow_list" split_words:"true"`
	URIAllowListMap map[string]glob.Glob
	Password        PasswordConfiguration    `json:"password"`
	JWT             JWTConfiguration         `json:"jwt"`
	Mailer          MailerConfiguration      `json:"mailer"`
	Sms             SmsProviderConfiguration `json:"sms"`
	DisableSignup   bool                     `json:"disable_signup" split_words:"true"`
	Hook            HookConfiguration        `json:"hook" split_words:"true"`
	Security        SecurityConfiguration    `json:"security"`
	Sessions        SessionsConfiguration    `json:"sessions"`
	MFA             MFAConfiguration         `json:"MFA"`
	SAML            SAMLConfiguration        `json:"saml"`
	WebAuthn        WebAuthnConfiguration    `json:"webauthn"`
	Passkey         PasskeyConfiguration     `json:"passkey"`
	CORS            CORSConfiguration        `json:"cors"`
	IndexWorker     IndexWorkerConfiguration `json:"index_worker" split_words:"true"`

	Experimental ExperimentalConfiguration `json:"experimental"`
	Reloading    ReloadingConfiguration    `json:"reloading"`

	// AuthSettingsVersion is the version of the settings the platform rendered into this
	// configuration (SUPATYPE_AUTH_SETTINGS_VERSION). Zero where nothing stamps one. The
	// settings endpoint reports it so a caller can tell a reload picked the new file up.
	AuthSettingsVersion int64 `json:"auth_settings_version" split_words:"true"`

	// TrustedTokenIssuers lists the outside token issuers whose tokens the token_exchange grant
	// swaps for a session. Set via SUPATYPE_TRUSTED_TOKEN_ISSUERS as a JSON array. Empty refuses
	// the grant.
	TrustedTokenIssuers TrustedTokenIssuers `json:"trusted_token_issuers" split_words:"true"`
}

type CORSConfiguration struct {
	AllowedHeaders []string `json:"allowed_headers" split_words:"true"`
}

func (c *CORSConfiguration) AllAllowedHeaders(defaults []string) []string {
	set := make(map[string]bool)
	for _, header := range defaults {
		set[header] = true
	}

	var result []string
	result = append(result, defaults...)

	for _, header := range c.AllowedHeaders {
		if !set[header] {
			result = append(result, header)
		}

		set[header] = true
	}

	return result
}

// EmailContentConfiguration holds the configuration for emails, both subjects and template URLs.
type EmailContentConfiguration struct {
	Invite           string `json:"invite"`
	Confirmation     string `json:"confirmation"`
	Recovery         string `json:"recovery"`
	EmailChange      string `json:"email_change" split_words:"true"`
	MagicLink        string `json:"magic_link" split_words:"true"`
	Reauthentication string `json:"reauthentication"`

	// Account Changes Notifications
	PasswordChangedNotification     string `json:"password_changed_notification" split_words:"true"`
	EmailChangedNotification        string `json:"email_changed_notification" split_words:"true"`
	PhoneChangedNotification        string `json:"phone_changed_notification" split_words:"true"`
	IdentityLinkedNotification      string `json:"identity_linked_notification" split_words:"true"`
	IdentityUnlinkedNotification    string `json:"identity_unlinked_notification" split_words:"true"`
	MFAFactorEnrolledNotification   string `json:"mfa_factor_enrolled_notification" split_words:"true"`
	MFAFactorUnenrolledNotification string `json:"mfa_factor_unenrolled_notification" split_words:"true"`
	// SSOLinkedNotification is sent whenever an SSO identity is first linked to an
	// existing account, which removes the account's other ways in. It has no
	// enabled switch: the address must learn its password is gone.
	SSOLinkedNotification string `json:"sso_linked_notification" split_words:"true"`
}

// NotificationsConfiguration holds the configuration for notification email states to indicate whether they are enabled or disabled.
type NotificationsConfiguration struct {
	PasswordChangedEnabled     bool `json:"password_changed_enabled" split_words:"true" default:"false"`
	EmailChangedEnabled        bool `json:"email_changed_enabled" split_words:"true" default:"false"`
	PhoneChangedEnabled        bool `json:"phone_changed_enabled" split_words:"true" default:"false"`
	IdentityLinkedEnabled      bool `json:"identity_linked_enabled" split_words:"true" default:"false"`
	IdentityUnlinkedEnabled    bool `json:"identity_unlinked_enabled" split_words:"true" default:"false"`
	MFAFactorEnrolledEnabled   bool `json:"mfa_factor_enrolled_enabled" split_words:"true" default:"false"`
	MFAFactorUnenrolledEnabled bool `json:"mfa_factor_unenrolled_enabled" split_words:"true" default:"false"`
}

type ProviderConfiguration struct {
	AnonymousUsers          AnonymousProviderConfiguration `json:"anonymous_users" split_words:"true"`
	Apple                   OAuthProviderConfiguration     `json:"apple"`
	Azure                   OAuthProviderConfiguration     `json:"azure"`
	Bitbucket               OAuthProviderConfiguration     `json:"bitbucket"`
	Discord                 OAuthProviderConfiguration     `json:"discord"`
	Facebook                OAuthProviderConfiguration     `json:"facebook"`
	Snapchat                OAuthProviderConfiguration     `json:"snapchat"`
	Figma                   OAuthProviderConfiguration     `json:"figma"`
	Fly                     OAuthProviderConfiguration     `json:"fly"`
	Github                  OAuthProviderConfiguration     `json:"github"`
	Gitlab                  OAuthProviderConfiguration     `json:"gitlab"`
	Google                  OAuthProviderConfiguration     `json:"google"`
	Kakao                   OAuthProviderConfiguration     `json:"kakao"`
	Notion                  OAuthProviderConfiguration     `json:"notion"`
	Keycloak                OAuthProviderConfiguration     `json:"keycloak"`
	Linkedin                OAuthProviderConfiguration     `json:"linkedin"`
	LinkedinOIDC            OAuthProviderConfiguration     `json:"linkedin_oidc" envconfig:"LINKEDIN_OIDC"`
	Spotify                 OAuthProviderConfiguration     `json:"spotify"`
	Slack                   OAuthProviderConfiguration     `json:"slack"`
	SlackOIDC               OAuthProviderConfiguration     `json:"slack_oidc" envconfig:"SLACK_OIDC"`
	Twitter                 OAuthProviderConfiguration     `json:"twitter"`
	Twitch                  OAuthProviderConfiguration     `json:"twitch"`
	VercelMarketplace       OAuthProviderConfiguration     `json:"vercel_marketplace" split_words:"true"`
	WorkOS                  OAuthProviderConfiguration     `json:"workos"`
	Email                   EmailProviderConfiguration     `json:"email"`
	Phone                   PhoneProviderConfiguration     `json:"phone"`
	X                       OAuthProviderConfiguration     `json:"x" envconfig:"X"`
	Zoom                    OAuthProviderConfiguration     `json:"zoom"`
	IosBundleId             string                         `json:"ios_bundle_id" split_words:"true"`
	RedirectURL             string                         `json:"redirect_url"`
	AllowedIdTokenIssuers   []string                       `json:"allowed_id_token_issuers" split_words:"true"`
	FlowStateExpiryDuration time.Duration                  `json:"flow_state_expiry_duration" split_words:"true"`

	// OIDCProviderCacheTTL controls how long OIDC discovery documents are cached.
	OIDCProviderCacheTTL time.Duration `json:"oidc_provider_cache_ttl" split_words:"true" default:"1h"`

	Web3Solana   SolanaConfiguration   `json:"web3_solana" split_words:"true"`
	Web3Ethereum EthereumConfiguration `json:"web3_ethereum" split_words:"true"`
}

type SolanaConfiguration struct {
	Enabled                 bool          `json:"enabled,omitempty" split_words:"true"`
	MaximumValidityDuration time.Duration `json:"maximum_validity_duration,omitempty" default:"10m" split_words:"true"`
}

type EthereumConfiguration struct {
	Enabled                 bool          `json:"enabled,omitempty" split_words:"true"`
	MaximumValidityDuration time.Duration `json:"maximum_validity_duration,omitempty" default:"10m" split_words:"true"`
}

type SMTPConfiguration struct {
	MaxFrequency   time.Duration `json:"max_frequency" split_words:"true"`
	Host           string        `json:"host"`
	Port           int           `json:"port,omitempty" default:"587"`
	User           string        `json:"user"`
	Pass           string        `json:"pass,omitempty"`
	AdminEmail     string        `json:"admin_email" split_words:"true"`
	SenderName     string        `json:"sender_name" split_words:"true"`
	Headers        string        `json:"headers"`
	LoggingEnabled bool          `json:"logging_enabled" split_words:"true" default:"false"`

	fromAddress       string              `json:"-"`
	normalizedHeaders map[string][]string `json:"-"`
}

func (c *SMTPConfiguration) Validate() error {
	headers := make(map[string][]string)

	if c.Headers != "" {
		err := json.Unmarshal([]byte(c.Headers), &headers)
		if err != nil {
			return fmt.Errorf("conf: SMTP headers not a map[string][]string format: %w", err)
		}
	}

	if len(headers) > 0 {
		c.normalizedHeaders = headers
	}

	mail := gomail.NewMessage()

	c.fromAddress = mail.FormatAddress(c.AdminEmail, c.SenderName)

	return nil
}

func (c *SMTPConfiguration) FromAddress() string {
	return c.fromAddress
}

func (c *SMTPConfiguration) NormalizedHeaders() map[string][]string {
	return c.normalizedHeaders
}

type MailerConfiguration struct {
	Autoconfirm bool `json:"autoconfirm"`

	// Credentials for the hosted mail providers. These were read straight from
	// the environment inside the mailer factory, under unprefixed names that
	// belonged to nobody, so they were invisible to anything describing this
	// service's configuration.
	ResendAPIKey string `json:"-" envconfig:"SUPATYPE_RESEND_API_KEY"`
	ResendFrom   string `json:"-" envconfig:"SUPATYPE_RESEND_FROM"`
	SESFrom      string `json:"-" envconfig:"SUPATYPE_SES_FROM"`
	// A project's own SES key and region, for a host with no ambient AWS credentials (Cloud).
	// Empty, the standard AWS provider chain applies.
	SESAccessKeyID              string `json:"-" envconfig:"SUPATYPE_SES_ACCESS_KEY_ID"`
	SESSecretAccessKey          string `json:"-" envconfig:"SUPATYPE_SES_SECRET_ACCESS_KEY"`
	SESRegion                   string `json:"-" envconfig:"SUPATYPE_SES_REGION"`
	AllowUnverifiedEmailSignIns bool   `json:"allow_unverified_email_sign_ins" split_words:"true" default:"false"`

	// WordingLocked makes every email go out with the built-in subject and body, and refuses saved
	// edits. The platform sets it (SUPATYPE_MAILER_WORDING_LOCKED) where mail goes through its own
	// sender; unset, as on self-host, nothing is locked.
	WordingLocked bool `json:"wording_locked" split_words:"true"`

	// RecordEmails (SUPATYPE_MAILER_RECORD_EMAILS) lets this server send the emails a model declares. It
	// also says that the mail account configured here is the project's own, which nothing else can tell.
	// Unset, such an email is recorded with the reason and not sent.
	RecordEmails bool `json:"record_emails" split_words:"true"`

	Subjects      EmailContentConfiguration  `json:"subjects"`
	Templates     EmailContentConfiguration  `json:"templates"`
	URLPaths      EmailContentConfiguration  `json:"url_paths"`
	Notifications NotificationsConfiguration `json:"notifications" split_words:"true"`

	SecureEmailChangeEnabled bool `json:"secure_email_change_enabled" split_words:"true" default:"true"`

	OtpExp    uint `json:"otp_exp" split_words:"true"`
	OtpLength int  `json:"otp_length" split_words:"true"`

	ExternalHosts []string `json:"external_hosts" split_words:"true"`

	// EXPERIMENTAL: All config below here may be removed in a future release.
	EmailBackgroundSending        bool   `json:"email_background_sending" split_words:"true" default:"false"`
	EmailValidationExtended       bool   `json:"email_validation_extended" split_words:"true" default:"false"`
	EmailValidationServiceURL     string `json:"email_validation_service_url" split_words:"true"`
	EmailValidationServiceHeaders string `json:"email_validation_service_headers" split_words:"true"`
	EmailValidationBlockedMX      string `json:"email_validation_blocked_mx" split_words:"true"`

	// Max size in bytes we will read from a template endpoint
	TemplateMaxSize int `json:"template_max_size" split_words:"true" default:"1000000"`

	// MailerProvider selects the email delivery backend.
	// Accepted values: "" or "smtp" (default, uses SMTP settings), "console", "resend", "ses".
	// When "console": emails are logged only (development).
	// When "resend": RESEND_API_KEY and RESEND_FROM env vars must be set.
	// When "ses": AWS credential chain is used; SES_FROM env var must be set.
	MailerProvider string `json:"mailer_provider" split_words:"true"`

	// The maximum age of a template before we consider it stale.
	TemplateMaxAge time.Duration `json:"template_max_age" split_words:"true" default:"10m"`

	// The time between retrying a failed template reload.
	TemplateRetryInterval time.Duration `json:"template_retry_interval" split_words:"true" default:"10s"`

	// If true enable background reloading of templates to avoid blocking
	// IO in requests.
	TemplateReloadingEnabled bool `json:"template_reloading_enabled" split_words:"true" default:"false"`

	// The maximum time a server may be idle before template reloading stops.
	// Note that even when the server is idle, a config reload will trigger a
	// template reload.
	TemplateReloadingMaxIdle time.Duration `json:"template_reloading_max_idle" split_words:"true" default:"20m"`

	serviceHeaders   map[string][]string `json:"-"`
	blockedMXRecords map[string]bool     `json:"-"`
}

func (c *MailerConfiguration) Validate() error {
	headers := make(map[string][]string)

	if c.EmailValidationServiceHeaders != "" {
		err := json.Unmarshal([]byte(c.EmailValidationServiceHeaders), &headers)
		if err != nil {
			return fmt.Errorf("conf: mailer validation headers not a map[string][]string format: %w", err)
		}
	}

	if len(headers) > 0 {
		c.serviceHeaders = headers
	}

	// EmailValidationBlockedMX is a JSON array in the config string for brevity.
	var blockedMXRecords map[string]bool
	if c.EmailValidationBlockedMX != "" {
		var blockedMXArray []string
		err := json.Unmarshal([]byte(c.EmailValidationBlockedMX), &blockedMXArray)
		if err != nil {
			return fmt.Errorf("conf: email_validation_blocked_mx is not a valid JSON array: %w", err)
		}
		blockedMXRecords = make(map[string]bool, len(blockedMXArray)*2)
		for _, record := range blockedMXArray {
			blockedMXRecords[record] = true
			blockedMXRecords[record+"."] = true
		}
	}

	c.blockedMXRecords = blockedMXRecords

	return nil
}

func (c *MailerConfiguration) GetEmailValidationServiceHeaders() map[string][]string {
	return c.serviceHeaders
}

func (c *MailerConfiguration) GetEmailValidationBlockedMXRecords() map[string]bool {
	return c.blockedMXRecords
}

type PhoneProviderConfiguration struct {
	Enabled bool `json:"enabled" default:"false"`
}

type SmsProviderConfiguration struct {
	Autoconfirm       bool               `json:"autoconfirm"`
	MaxFrequency      time.Duration      `json:"max_frequency" split_words:"true"`
	OtpExp            uint               `json:"otp_exp" split_words:"true"`
	OtpLength         int                `json:"otp_length" split_words:"true"`
	Provider          string             `json:"provider"`
	Template          string             `json:"template"`
	TestOTP           map[string]string  `json:"test_otp" split_words:"true"`
	TestOTPValidUntil Time               `json:"test_otp_valid_until" split_words:"true"`
	SMSTemplate       *template.Template `json:"-"`

	Twilio       TwilioProviderConfiguration       `json:"twilio"`
	TwilioVerify TwilioVerifyProviderConfiguration `json:"twilio_verify" split_words:"true"`
	Messagebird  MessagebirdProviderConfiguration  `json:"messagebird"`
	Textlocal    TextlocalProviderConfiguration    `json:"textlocal"`
	Vonage       VonageProviderConfiguration       `json:"vonage"`
}

func (c *SmsProviderConfiguration) GetTestOTP(phone string, now time.Time) (string, bool) {
	if c.TestOTP != nil && (c.TestOTPValidUntil.Time.IsZero() || now.Before(c.TestOTPValidUntil.Time)) {
		testOTP, ok := c.TestOTP[phone]
		return testOTP, ok
	}

	return "", false
}

type TwilioProviderConfiguration struct {
	AccountSid        string `json:"account_sid" split_words:"true"`
	AuthToken         string `json:"auth_token" split_words:"true"`
	MessageServiceSid string `json:"message_service_sid" split_words:"true"`
	ContentSid        string `json:"content_sid" split_words:"true"`
}

type TwilioVerifyProviderConfiguration struct {
	AccountSid        string `json:"account_sid" split_words:"true"`
	AuthToken         string `json:"auth_token" split_words:"true"`
	MessageServiceSid string `json:"message_service_sid" split_words:"true"`
}

type MessagebirdProviderConfiguration struct {
	AccessKey  string `json:"access_key" split_words:"true"`
	Originator string `json:"originator" split_words:"true"`
}

type TextlocalProviderConfiguration struct {
	ApiKey string `json:"api_key" split_words:"true"`
	Sender string `json:"sender" split_words:"true"`
}

type VonageProviderConfiguration struct {
	ApiKey    string `json:"api_key" split_words:"true"`
	ApiSecret string `json:"api_secret" split_words:"true"`
	From      string `json:"from" split_words:"true"`
}

type CaptchaConfiguration struct {
	Enabled  bool   `json:"enabled" default:"false"`
	Provider string `json:"provider" default:"hcaptcha"`
	Secret   string `json:"provider_secret"`
	// SiteKey is the public half of the provider key pair. It is not a secret: the
	// widget in the browser needs it, and the settings endpoint publishes it.
	SiteKey string `json:"site_key" split_words:"true"`
	// Timeout bounds the call to the captcha provider. It was read straight from
	// the environment inside a package init, which meant a bad value crashed the
	// process before configuration was loaded and could report anything useful.
	Timeout time.Duration `json:"timeout" default:"10s"`
}

func (c *CaptchaConfiguration) Validate() error {
	if !c.Enabled {
		return nil
	}

	if c.Provider != "hcaptcha" && c.Provider != "turnstile" {
		return fmt.Errorf("unsupported captcha provider: %s", c.Provider)
	}

	c.Secret = strings.TrimSpace(c.Secret)

	if c.Secret == "" {
		return errors.New("captcha provider secret is empty")
	}

	return nil
}

// DatabaseEncryptionConfiguration configures Auth to encrypt certain columns.
// Once Encrypt is set to true, data will start getting encrypted with the
// provided encryption key. Setting it to false just stops encryption from
// going on further, but DecryptionKeys would have to contain the same key so
// the encrypted data remains accessible.
type DatabaseEncryptionConfiguration struct {
	Encrypt bool `json:"encrypt"`

	EncryptionKeyID string `json:"encryption_key_id" split_words:"true"`
	EncryptionKey   string `json:"-" split_words:"true"`

	DecryptionKeys map[string]string `json:"-" split_words:"true"`
}

func (c *DatabaseEncryptionConfiguration) Validate() error {
	if c.Encrypt {
		if c.EncryptionKeyID == "" {
			return errors.New("conf: encryption key ID must be specified")
		}

		decodedKey, err := base64.RawURLEncoding.DecodeString(c.EncryptionKey)
		if err != nil {
			return err
		}

		if len(decodedKey) != 256/8 {
			return errors.New("conf: encryption key is not 256 bits")
		}

		if c.DecryptionKeys == nil || c.DecryptionKeys[c.EncryptionKeyID] == "" {
			return errors.New("conf: encryption key must also be present in decryption keys")
		}
	}

	for id, key := range c.DecryptionKeys {
		decodedKey, err := base64.RawURLEncoding.DecodeString(key)
		if err != nil {
			return err
		}

		if len(decodedKey) != 256/8 {
			return fmt.Errorf("conf: decryption key with ID %q must be 256 bits", id)
		}
	}

	return nil
}

type SecurityConfiguration struct {
	Captcha                               CaptchaConfiguration `json:"captcha"`
	RefreshTokenUpgradePercentage         int                  `json:"refresh_token_upgrade_percentage" split_words:"true"`
	RefreshTokenAlgorithmVersion          int                  `json:"refresh_token_algorithm_version" split_words:"true"`
	RefreshTokenRotationEnabled           bool                 `json:"refresh_token_rotation_enabled" split_words:"true" default:"true"`
	RefreshTokenReuseInterval             int                  `json:"refresh_token_reuse_interval" split_words:"true"`
	RefreshTokenAllowReuse                bool                 `json:"refresh_token_allow_reuse" split_words:"true"`
	UpdatePasswordRequireReauthentication bool                 `json:"update_password_require_reauthentication" split_words:"true"`
	UpdatePasswordRequireCurrentPassword  bool                 `json:"update_password_require_current_password" split_words:"true"`
	ManualLinkingEnabled                  bool                 `json:"manual_linking_enabled" split_words:"true" default:"false"`
	StForwardedForEnabled                 bool                 `json:"st_forwarded_for_enabled" split_words:"true" default:"false"`

	// ForwardingSecret is SUPATYPE_SECURITY_FORWARDING_SECRET, held only by this stack's own gateway and
	// workers. A request that presents it in St-Forwarding-Secret may name the end user's address; any
	// other request is counted against the connection it came from. Empty keeps the older behaviour of
	// believing a forwarded address from any sender. Never serialised, so no config dump carries it.
	ForwardingSecret string `json:"-" split_words:"true"`

	DBEncryption DatabaseEncryptionConfiguration `json:"database_encryption" split_words:"true"`
}

func (c *SecurityConfiguration) Validate() error {
	if err := c.Captcha.Validate(); err != nil {
		return err
	}

	if err := c.DBEncryption.Validate(); err != nil {
		return err
	}

	if c.RefreshTokenAlgorithmVersion < 0 || c.RefreshTokenAlgorithmVersion > 2 {
		return fmt.Errorf("refresh token algorithm version must be 0, 1 or 2 but was %v", c.RefreshTokenAlgorithmVersion)
	}

	if c.RefreshTokenUpgradePercentage < 0 || c.RefreshTokenUpgradePercentage > 100 {
		return fmt.Errorf("refresh token upgrade percentage must be between 0 and 100, but was %v", c.RefreshTokenUpgradePercentage)
	}

	return nil
}

// loadEnvironment is the production loader behind LoadGlobal and the server's -c
// flag: a named file replaces variables the environment already sets.
func loadEnvironment(filename string) error {
	return loadEnvFile(filename, godotenv.Overload)
}

// loadEnvironmentKeepingEnv is the test loader: a named file only fills variables
// the environment leaves unset, so a shell value beats hack/test.env.
func loadEnvironmentKeepingEnv(filename string) error {
	return loadEnvFile(filename, godotenv.Load)
}

// loadEnvFile reads filename with load, or the optional .env in the working
// directory (never replacing the environment) when filename is empty.
func loadEnvFile(filename string, load func(...string) error) error {
	var err error
	if filename != "" {
		err = load(filename)
	} else {
		err = godotenv.Load()
		// handle if .env file does not exist, this is OK
		if os.IsNotExist(err) {
			return nil
		}
	}
	return err
}

// Moving away from the existing HookConfig so we can get a fresh start.
type HookConfiguration struct {
	MFAVerificationAttempt      ExtensibilityPointConfiguration `json:"mfa_verification_attempt" split_words:"true"`
	PasswordVerificationAttempt ExtensibilityPointConfiguration `json:"password_verification_attempt" split_words:"true"`
	CustomAccessToken           ExtensibilityPointConfiguration `json:"custom_access_token" split_words:"true"`
	SendEmail                   ExtensibilityPointConfiguration `json:"send_email" split_words:"true"`
	SendSMS                     ExtensibilityPointConfiguration `json:"send_sms" split_words:"true"`

	BeforeUserCreated ExtensibilityPointConfiguration `json:"before_user_created" split_words:"true"`
	AfterUserCreated  ExtensibilityPointConfiguration `json:"after_user_created" split_words:"true"`
}

type HTTPHookSecrets []string

func (h *HTTPHookSecrets) Decode(value string) error {
	parts := strings.Split(value, "|")
	for _, part := range parts {
		if part != "" {
			*h = append(*h, part)
		}
	}

	return nil
}

type ExtensibilityPointConfiguration struct {
	URI     string `json:"uri"`
	Enabled bool   `json:"enabled"`
	// For internal use together with Postgres Hook. Not publicly exposed.
	HookName string `json:"-"`
	// We use | as a separator for keys and : as a separator for keys within a keypair. For instance: v1,whsec_test|v1a,whpk_myother:v1a,whsk_testkey|v1,whsec_secret3
	HTTPHookSecrets HTTPHookSecrets `json:"secrets" envconfig:"secrets"`
}

func (h *HookConfiguration) Validate() error {
	points := []ExtensibilityPointConfiguration{
		h.MFAVerificationAttempt,
		h.PasswordVerificationAttempt,
		h.CustomAccessToken,
		h.SendSMS,
		h.SendEmail,
		h.BeforeUserCreated,
		h.AfterUserCreated,
	}
	for _, point := range points {
		if err := point.ValidateExtensibilityPoint(); err != nil {
			return err
		}
	}
	return nil
}

// LogURI is the hook's address as a log may show it: scheme, host and path. User info and the query can
// hold secrets.
func (e *ExtensibilityPointConfiguration) LogURI() string {
	u, err := e.parseURI()
	if err != nil {
		return "unreadable address"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}).String()
}

// parseURI reads the address. Its error leaves the address out, which url.Parse repeats.
func (e *ExtensibilityPointConfiguration) parseURI() (*url.URL, error) {
	u, err := url.Parse(e.URI)
	if err != nil {
		return nil, errors.New("hook address is not a valid URL")
	}
	return u, nil
}

func (e *ExtensibilityPointConfiguration) ValidateExtensibilityPoint() error {
	if e.URI == "" {
		return nil
	}
	u, err := e.parseURI()
	if err != nil {
		return err
	}
	switch strings.ToLower(u.Scheme) {
	case "pg-functions":
		return validatePostgresPath(u)
	case "http":
		hostname := u.Hostname()
		if hostname == "localhost" || hostname == "127.0.0.1" || hostname == "::1" || hostname == "host.docker.internal" {
			return validateHTTPHookSecrets(e.HTTPHookSecrets)
		}
		return fmt.Errorf("only localhost, 127.0.0.1, and ::1 are supported with http")
	case "https":
		if err := validateHTTPHookHost(u.Hostname()); err != nil {
			return err
		}
		return validateHTTPHookSecrets(e.HTTPHookSecrets)
	default:
		return fmt.Errorf("only postgres hooks and HTTPS functions are supported at the moment")
	}
}

// lookupIP is net.LookupIP; tests replace it to avoid real DNS.
var lookupIP = net.LookupIP

// validateHTTPHookHost rejects localhost and hosts that resolve to addresses
// outside the public internet. An unresolvable name is allowed here; the dial
// guard refuses a non-public address at runtime.
func validateHTTPHookHost(hostname string) error {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostname)), ".")
	if host == "" {
		return fmt.Errorf("https hook must have a host")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return fmt.Errorf("https hook cannot target localhost")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !cimd.PublicIP(addr) {
			return fmt.Errorf("https hook cannot target non-public address %s", hostname)
		}
		return nil
	}
	ips, err := lookupIP(host)
	if err != nil {
		return nil
	}
	for _, ip := range ips {
		addr, ok := netip.AddrFromSlice(ip)
		if !ok || !cimd.PublicIP(addr) {
			return fmt.Errorf("https hook host %s resolves to a non-public address", hostname)
		}
	}
	return nil
}

func validatePostgresPath(u *url.URL) error {
	pathParts := strings.Split(u.Path, "/")
	if len(pathParts) < 3 {
		return fmt.Errorf("URI path does not contain enough parts")
	}

	schema := pathParts[1]
	table := pathParts[2]
	// Validate schema and table names
	if !postgresNamesRegexp.MatchString(schema) {
		return fmt.Errorf("invalid schema name: %s", schema)
	}
	if !postgresNamesRegexp.MatchString(table) {
		return fmt.Errorf("invalid table name: %s", table)
	}
	return nil
}

// IsSymmetricHookSecret reports whether secret is a v1 hook secret in the shape
// an HTTP hook is required to have, which holds a key.
func IsSymmetricHookSecret(secret string) bool {
	return symmetricSecretFormat.MatchString(secret)
}

func isValidSecretFormat(secret string) bool {
	return symmetricSecretFormat.MatchString(secret) || asymmetricSecretFormat.MatchString(secret)
}

func validateHTTPHookSecrets(secrets []string) error {
	for _, secret := range secrets {
		if !isValidSecretFormat(secret) {
			return fmt.Errorf("invalid secret format")
		}
	}
	return nil
}

func (e *ExtensibilityPointConfiguration) PopulateExtensibilityPoint() error {
	u, err := e.parseURI()
	if err != nil {
		return err
	}
	if u.Scheme == "pg-functions" {
		pathParts := strings.Split(u.Path, "/")
		e.HookName = fmt.Sprintf("%q.%q", pathParts[1], pathParts[2])
	}
	return nil
}

// LoadFile calls godotenv.Load() when the given filename is empty ignoring any
// errors loading, otherwise it calls godotenv.Overload(filename).
//
// godotenv.Load: preserves env, ".env" path is optional
// godotenv.Overload: overrides env, "filename" path must exist
func LoadFile(filename string) error {
	return loadEnvironment(filename)
}

// LoadFileKeepingEnv is LoadFile for tests: a variable the environment already
// sets beats the file, so a test run can aim DATABASE_URL at a private database.
func LoadFileKeepingEnv(filename string) error {
	return loadEnvironmentKeepingEnv(filename)
}

// LoadDirectory does nothing when configDir is empty, otherwise it will attempt
// to load a list of configuration files located in configDir by using ReadDir
// to obtain a sorted list of files containing a .env suffix.
//
// When the list is empty it will do nothing, otherwise it passes the file list
// to godotenv.Overload to pull them into the current environment.
func LoadDirectory(configDir string) error {
	if configDir == "" {
		return nil
	}

	// Returns entries sorted by filename
	ents, err := os.ReadDir(configDir)
	if err != nil {
		// We mimic the behavior of LoadGlobal here, if an explicit path is
		// provided we return an error.
		return err
	}

	var paths []string
	for _, ent := range ents {
		if ent.IsDir() {
			continue // ignore directories
		}

		// We only read files ending in .env
		name := ent.Name()
		if !strings.HasSuffix(name, ".env") {
			continue
		}

		// ent.Name() does not include the watch dir.
		paths = append(paths, filepath.Join(configDir, name))
	}

	// If at least one path was found we load the configuration files in the
	// directory. We don't call override without config files because it will
	// override the env vars previously set with a ".env", if one exists.
	return loadDirectoryPaths(paths...)
}

func loadDirectoryPaths(p ...string) error {
	// If at least one path was found we load the configuration files in the
	// directory. We don't call override without config files because it will
	// override the env vars previously set with a ".env", if one exists.
	if len(p) > 0 {
		if err := godotenv.Overload(p...); err != nil {
			return err
		}
	}
	return nil
}

// LoadGlobalFromEnv will return a new *GlobalConfiguration value from the
// currently configured environment.
func LoadGlobalFromEnv() (*GlobalConfiguration, error) {
	config := new(GlobalConfiguration)
	if err := loadGlobal(config); err != nil {
		return nil, err
	}
	return config, nil
}

func LoadGlobal(filename string) (*GlobalConfiguration, error) {
	return loadGlobalFrom(filename, loadEnvironment)
}

// LoadGlobalKeepingEnv is LoadGlobal for tests: the file never replaces a
// variable the environment already sets. Production uses LoadGlobal.
func LoadGlobalKeepingEnv(filename string) (*GlobalConfiguration, error) {
	return loadGlobalFrom(filename, loadEnvironmentKeepingEnv)
}

func loadGlobalFrom(filename string, load func(string) error) (*GlobalConfiguration, error) {
	if err := load(filename); err != nil {
		return nil, err
	}

	config := new(GlobalConfiguration)
	if err := loadGlobal(config); err != nil {
		return nil, err
	}
	return config, nil
}

// EnvPrefix is the prefix for every variable in this struct.
//
// It replaced a prefix inherited from the upstream project this service was
// forked from, which named 573 variables after a component Supatype does not
// have.
// One prefix for the whole service means a deployment's configuration reads as
// one thing rather than as two products sharing a process.
const EnvPrefix = "supatype"

func loadGlobal(config *GlobalConfiguration) error {
	if err := envparse.Process(EnvPrefix, config); err != nil {
		return err
	}

	if err := config.ApplyDefaults(); err != nil {
		return err
	}

	if err := config.Validate(); err != nil {
		return err
	}
	return populateGlobal(config)
}

func populateGlobal(config *GlobalConfiguration) error {
	if config.Hook.PasswordVerificationAttempt.Enabled {
		if err := config.Hook.PasswordVerificationAttempt.PopulateExtensibilityPoint(); err != nil {
			return err
		}
	}

	if config.Hook.SendSMS.Enabled {
		if err := config.Hook.SendSMS.PopulateExtensibilityPoint(); err != nil {
			return err
		}
	}
	if config.Hook.SendEmail.Enabled {
		if err := config.Hook.SendEmail.PopulateExtensibilityPoint(); err != nil {
			return err
		}
	}

	if config.Hook.MFAVerificationAttempt.Enabled {
		if err := config.Hook.MFAVerificationAttempt.PopulateExtensibilityPoint(); err != nil {
			return err
		}
	}

	if config.Hook.CustomAccessToken.Enabled {
		if err := config.Hook.CustomAccessToken.PopulateExtensibilityPoint(); err != nil {
			return err
		}
	}

	if config.Hook.BeforeUserCreated.Enabled {
		if err := config.Hook.BeforeUserCreated.PopulateExtensibilityPoint(); err != nil {
			return err
		}
	}

	if config.Hook.AfterUserCreated.Enabled {
		if err := config.Hook.AfterUserCreated.PopulateExtensibilityPoint(); err != nil {
			return err
		}
	}

	if config.SAML.Enabled {
		if err := config.SAML.PopulateFields(); err != nil {
			return err
		}
	} else {
		config.SAML.PrivateKey = ""
		config.SAML.NextPrivateKey = ""
	}

	if config.Sms.Provider != "" {
		SMSTemplate := config.Sms.Template
		if SMSTemplate == "" {
			SMSTemplate = "Your code is {{ .Code }}"
		}
		template, err := template.New("").Parse(SMSTemplate)
		if err != nil {
			return err
		}
		config.Sms.SMSTemplate = template
	}

	if config.MFA.Phone.EnrollEnabled || config.MFA.Phone.VerifyEnabled {
		smsTemplate := config.MFA.Phone.Template
		if smsTemplate == "" {
			smsTemplate = "Your code is {{ .Code }}"
		}
		template, err := template.New("").Parse(smsTemplate)
		if err != nil {
			return err
		}
		config.MFA.Phone.SMSTemplate = template
	}

	return nil
}

// ApplyDefaults sets defaults for a GlobalConfiguration
func (config *GlobalConfiguration) ApplyDefaults() error {
	// The namespace is trimmed here, once, and an empty one takes the default the struct tag
	// gives an unset variable. Validate then only refuses a name that cannot be used.
	config.DB.Namespace = strings.TrimSpace(config.DB.Namespace)
	if config.DB.Namespace == "" {
		config.DB.Namespace = "auth"
	}
	if len(config.JWT.AdminRoles) == 0 {
		config.JWT.AdminRoles = []string{"service_role", "supatype_admin"}
	}
	if config.JWT.DefaultGroupName == "" {
		config.JWT.DefaultGroupName = "authenticated"
	}
	// Users are stored with, and looked up by, this audience. Unset, it was empty
	// and every host had to remember to set it to match the users it already held.
	if config.JWT.Aud == "" {
		config.JWT.Aud = "authenticated"
	}

	if config.JWT.Exp == 0 {
		config.JWT.Exp = 3600
	}
	if config.JWT.OAuthExp == 0 {
		config.JWT.OAuthExp = DefaultOAuthAccessTokenExp
	}

	// Discovery documents and the iss claim need an absolute issuer. Unset, it is the public
	// API address the gateway serves auth under, so relative endpoints are never advertised.
	if config.JWT.Issuer == "" && config.API.ExternalURL != "" {
		config.JWT.Issuer = strings.TrimRight(config.API.ExternalURL, "/") + "/auth/v1"
	}

	if len(config.JWT.Keys) == 0 {
		// transform the secret into a JWK for consistency
		if err := config.applyDefaultsJWT([]byte(config.JWT.Secret)); err != nil {
			return err
		}
	}

	if config.JWT.ValidMethods == nil {
		config.JWT.ValidMethods = []string{}
		for _, key := range config.JWT.Keys {
			alg := GetSigningAlg(key.PublicKey)
			config.JWT.ValidMethods = append(config.JWT.ValidMethods, alg.Alg())
		}

	}

	if config.Mailer.Autoconfirm && config.Mailer.AllowUnverifiedEmailSignIns {
		return errors.New("cannot enable both SUPATYPE_MAILER_AUTOCONFIRM and SUPATYPE_MAILER_ALLOW_UNVERIFIED_EMAIL_SIGN_INS")
	}

	if config.Mailer.URLPaths.Invite == "" {
		config.Mailer.URLPaths.Invite = "/verify"
	}

	if config.Mailer.URLPaths.Confirmation == "" {
		config.Mailer.URLPaths.Confirmation = "/verify"
	}

	if config.Mailer.URLPaths.Recovery == "" {
		config.Mailer.URLPaths.Recovery = "/verify"
	}

	if config.Mailer.URLPaths.EmailChange == "" {
		config.Mailer.URLPaths.EmailChange = "/verify"
	}

	if config.Mailer.OtpExp == 0 {
		config.Mailer.OtpExp = 86400 // 1 day
	}

	if config.Mailer.OtpLength == 0 || config.Mailer.OtpLength < 6 || config.Mailer.OtpLength > 10 {
		// 6-digit otp by default
		config.Mailer.OtpLength = 6
	}

	if config.SMTP.MaxFrequency == 0 {
		config.SMTP.MaxFrequency = 1 * time.Minute
	}

	if config.Sms.MaxFrequency == 0 {
		config.Sms.MaxFrequency = 1 * time.Minute
	}

	if config.Sms.OtpExp == 0 {
		config.Sms.OtpExp = 60
	}

	if config.Sms.OtpLength == 0 || config.Sms.OtpLength < 6 || config.Sms.OtpLength > 10 {
		// 6-digit otp by default
		config.Sms.OtpLength = 6
	}

	if config.Sms.TestOTP != nil {
		formatTestOtps := make(map[string]string)
		for phone, otp := range config.Sms.TestOTP {
			phone = strings.ReplaceAll(strings.TrimPrefix(phone, "+"), " ", "")
			formatTestOtps[phone] = otp
		}
		config.Sms.TestOTP = formatTestOtps
	}

	if len(config.Sms.Template) == 0 {
		config.Sms.Template = ""
	}

	if config.URIAllowList == nil {
		config.URIAllowList = []string{}
	}

	if config.URIAllowList != nil {
		config.URIAllowListMap = make(map[string]glob.Glob)
		for _, uri := range config.URIAllowList {
			g, err := glob.Compile(uri, '.', '/')
			if err != nil {
				return fmt.Errorf("invalid uri_allow_list pattern %q: %w", uri, err)
			}
			config.URIAllowListMap[uri] = g
		}
	}

	if config.Password.MinLength < defaultMinPasswordLength {
		config.Password.MinLength = defaultMinPasswordLength
	}

	if config.MFA.ChallengeExpiryDuration < defaultChallengeExpiryDuration {
		config.MFA.ChallengeExpiryDuration = defaultChallengeExpiryDuration
	}

	if config.MFA.FactorExpiryDuration < defaultFactorExpiryDuration {
		config.MFA.FactorExpiryDuration = defaultFactorExpiryDuration
	}

	if config.MFA.Phone.MaxFrequency == 0 {
		config.MFA.Phone.MaxFrequency = 1 * time.Minute
	}

	if config.MFA.Phone.OtpLength < 6 || config.MFA.Phone.OtpLength > 10 {
		// 6-digit otp by default
		config.MFA.Phone.OtpLength = 6
	}

	if config.External.FlowStateExpiryDuration < defaultFlowStateExpiryDuration {
		config.External.FlowStateExpiryDuration = defaultFlowStateExpiryDuration
	}

	if len(config.External.AllowedIdTokenIssuers) == 0 {
		config.External.AllowedIdTokenIssuers = append(config.External.AllowedIdTokenIssuers, "https://appleid.apple.com", "https://accounts.google.com")
	}

	return nil
}
func (config *GlobalConfiguration) applyDefaultsJWT(secret []byte) error {
	// transform the secret into a JWK for consistency
	privKey, err := jwk.FromRaw(secret)
	if err != nil {
		return err
	}
	return config.applyDefaultsJWTPrivateKey(privKey)
}

func (config *GlobalConfiguration) applyDefaultsJWTPrivateKey(privKey jwk.Key) error {
	if config.JWT.KeyID != "" {
		if err := privKey.Set(jwk.KeyIDKey, config.JWT.KeyID); err != nil {
			return err
		}
	}
	if privKey.Algorithm().String() == "" {
		if err := privKey.Set(jwk.AlgorithmKey, jwt.SigningMethodHS256.Name); err != nil {
			return err
		}
	}
	if err := privKey.Set(jwk.KeyUsageKey, "sig"); err != nil {
		return err
	}
	if len(privKey.KeyOps()) == 0 {
		if err := privKey.Set(jwk.KeyOpsKey, jwk.KeyOperationList{jwk.KeyOpSign, jwk.KeyOpVerify}); err != nil {
			return err
		}
	}
	pubKey, err := privKey.PublicKey()
	if err != nil {
		return err
	}
	config.JWT.Keys = make(JwtKeysDecoder)
	config.JWT.Keys[config.JWT.KeyID] = JwkInfo{
		PublicKey:  pubKey,
		PrivateKey: privKey,
	}
	return nil
}

// IsDevMode reports whether SUPATYPE_MODE is "dev". Unset is not dev.
func (c *GlobalConfiguration) IsDevMode() bool {
	return strings.TrimSpace(c.Mode) == "dev"
}

// Validate validates all of configuration.
func (c *GlobalConfiguration) Validate() error {
	validatables := []interface {
		Validate() error
	}{
		&c.API,
		&c.DB,
		&c.Tracing,
		&c.Metrics,
		&c.SMTP,
		&c.Mailer,
		&c.SAML,
		&c.Security,
		&c.Sessions,
		&c.Hook,
		&c.OAuthServer,
		&c.JWT.Keys,
		&c.TrustedTokenIssuers,
	}

	for _, validatable := range validatables {
		if err := validatable.Validate(); err != nil {
			return err
		}
	}

	if c.Passkey.Enabled {
		if err := c.WebAuthn.Validate(); err != nil {
			return err
		}
	}

	return nil
}

func (o *OAuthProviderConfiguration) ValidateOAuth() error {
	if !o.Enabled {
		return errors.New("provider is not enabled")
	}
	if len(o.ClientID) == 0 {
		return errors.New("missing OAuth client ID")
	}
	if o.Secret == "" {
		return errors.New("missing OAuth secret")
	}
	if o.RedirectURI == "" {
		return errors.New("missing redirect URI")
	}
	return nil
}

func (t *TwilioProviderConfiguration) Validate() error {
	if t.AccountSid == "" {
		return errors.New("missing Twilio account SID")
	}
	if t.AuthToken == "" {
		return errors.New("missing Twilio auth token")
	}
	if t.MessageServiceSid == "" {
		return errors.New("missing Twilio message service SID or Twilio phone number")
	}
	return nil
}

func (t *TwilioVerifyProviderConfiguration) Validate() error {
	if t.AccountSid == "" {
		return errors.New("missing Twilio account SID")
	}
	if t.AuthToken == "" {
		return errors.New("missing Twilio auth token")
	}
	if t.MessageServiceSid == "" {
		return errors.New("missing Twilio message service SID or Twilio phone number")
	}
	return nil
}

func (t *MessagebirdProviderConfiguration) Validate() error {
	if t.AccessKey == "" {
		return errors.New("missing Messagebird access key")
	}
	if t.Originator == "" {
		return errors.New("missing Messagebird originator")
	}
	return nil
}

func (t *TextlocalProviderConfiguration) Validate() error {
	if t.ApiKey == "" {
		return errors.New("missing Textlocal API key")
	}
	if t.Sender == "" {
		return errors.New("missing Textlocal sender")
	}
	return nil
}

func (t *VonageProviderConfiguration) Validate() error {
	if t.ApiKey == "" {
		return errors.New("missing Vonage API key")
	}
	if t.ApiSecret == "" {
		return errors.New("missing Vonage API secret")
	}
	if t.From == "" {
		return errors.New("missing Vonage 'from' parameter")
	}
	return nil
}

func (t *SmsProviderConfiguration) IsTwilioVerifyProvider() bool {
	return t.Provider == "twilio_verify"
}

// IndexWorkerConfiguration holds the configuration for creating database indexes on the users table.
type IndexWorkerConfiguration struct {
	// An opt-in: when true, indexes are always created and the threshold is ignored.
	EnsureUserSearchIndexesExist bool `json:"ensure_user_search_indexes_exist" split_words:"true" default:"false"`
	// A progressive rollout: when above 0, indexes are created only while the user
	// count is at or below this threshold.
	// A value of 0 means disabled. Has no effect when EnsureUserSearchIndexesExist is true.
	MaxUsersThreshold int64 `json:"max_users_threshold" split_words:"true" default:"0"`
}

// DirectoryError is a failure to read the configuration directory, as opposed
// to the base file. LoadEnvFiles wraps it so a caller that tolerates a missing
// directory can tell the two apart.
type DirectoryError struct{ Err error }

func (e *DirectoryError) Error() string { return e.Err.Error() }
func (e *DirectoryError) Unwrap() error { return e.Err }

// LoadEnvFiles pulls the base file and then the configuration directory into
// the environment, the directory overriding the file. This is the one place
// that order lives. A directory failure is returned as a *DirectoryError after
// the file has loaded, so the caller decides whether it is fatal.
func LoadEnvFiles(file, dir string) error {
	if err := LoadFile(file); err != nil {
		return err
	}
	if err := LoadDirectory(dir); err != nil {
		return &DirectoryError{Err: err}
	}
	return nil
}

// LoadGlobalWithDir is LoadEnvFiles followed by decoding the environment, with
// any error returned.
func LoadGlobalWithDir(file, dir string) (*GlobalConfiguration, error) {
	if err := LoadEnvFiles(file, dir); err != nil {
		return nil, err
	}
	return LoadGlobalFromEnv()
}

// LoadGlobalFromDirectory re-reads only the configuration directory and then
// decodes the environment: what a reload does, the base file having been read
// once at start.
func LoadGlobalFromDirectory(dir string) (*GlobalConfiguration, error) {
	if err := LoadDirectory(dir); err != nil {
		return nil, err
	}
	return LoadGlobalFromEnv()
}

// HasResourcePolicy reports whether the instance restricts which resources an OAuth client may be
// issued tokens for, by an allow-list or a scope policy. Instances with neither keep the older
// behaviour of issuing the user audience when no resource was asked for.
//
// Validate already requires AllowedResources whenever ResourceScopes is set, so at load the second
// clause adds nothing. It stays for configurations built without Validate (tests, embedded use), so a
// scope policy alone still switches the policy on; Validate is what guarantees the pairing at load.
func (c *OAuthServerConfiguration) HasResourcePolicy() bool {
	return len(c.AllowedResources) > 0 || len(c.ResourceScopes) > 0
}
