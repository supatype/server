package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/envparse"
	"github.com/supatype/server/internal/mcpproof"
)

// mcpDefaultListen is the address the service listens on when none is set. The Listen struct tag
// below must spell the same value, since a tag cannot name a constant.
const mcpDefaultListen = ":8090"

// The ways the MCP service decides what a request is for.
const (
	// MCPTenancyFixed serves one project, named by SUPATYPE_MCP_PROJECT_REF.
	MCPTenancyFixed = "fixed"
	// MCPTenancyHeader serves many, each named by the X-Supatype-Tenant header Kong sets.
	MCPTenancyHeader = "header"
	// MCPTenancyPlatform serves the platform MCP (account tools) and no project: it holds no JWT
	// secret and no database, and sends each token to the control plane to be checked.
	MCPTenancyPlatform = "platform"
)

// mcpPlatformResourcePath is where the platform MCP is mounted, so the resource URL must end in it.
const mcpPlatformResourcePath = "/mcp"

// mcpTenantPlaceholder is what an MCP URL template names the project with.
const mcpTenantPlaceholder = "{tenant}"

// The most a project may set its own app MCP caps to, until the operator changes the ceiling
// environment variables. They are kept here, together, so changing one is a one line change. The
// envconfig tags below must spell the same values, since a tag cannot name a constant; a test holds
// them together. The per-project ceiling equals its default, so a project can only lower that cap.
const (
	MCPDefaultAppCeilingCallsPerUser          = 4
	MCPDefaultAppCeilingCallsPerUserPerMinute = 300
	MCPDefaultAppCeilingCallsPerProject       = 64
)

// MCP is the project MCP service's settings (cmd/mcp). It holds no project
// secret: every token is verified by the project's own gateway.
type MCP struct {
	// Tenancy is MCPTenancyFixed, MCPTenancyHeader or MCPTenancyPlatform.
	Tenancy string `envconfig:"SUPATYPE_MCP_TENANCY" default:"fixed"`

	// ProjectRef names the one project a fixed deployment serves.
	ProjectRef string `envconfig:"SUPATYPE_MCP_PROJECT_REF"`
	// PublicURL is the fixed project's public API origin. The MCP resource is
	// <it>/mcp and the token issuer <it>/auth/v1.
	PublicURL string `envconfig:"SUPATYPE_MCP_PUBLIC_URL"`
	// GatewayURL is the fixed project's gateway, an absolute http(s) URL with no
	// query. Tokens are verified there and every data call goes there.
	GatewayURL string `envconfig:"SUPATYPE_MCP_GATEWAY_URL"`
	// AllowedOrigins are the fixed project's other origins, its verified custom domains, comma separated:
	// the origins of the auth server's SUPATYPE_OAUTH_SERVER_ALLOWED_RESOURCES. A request on any host not
	// listed here, and not PublicURL, is treated as arriving on PublicURL.
	AllowedOrigins string `envconfig:"SUPATYPE_MCP_ALLOWED_ORIGINS"`

	// OriginTemplate is the public API origin of any project, with {tenant}
	// where its reference goes, for header tenancy.
	OriginTemplate string `envconfig:"SUPATYPE_MCP_ORIGIN_TEMPLATE"`
	// GatewayURLTemplate is the gateway of any project, with {tenant}, for
	// header tenancy.
	GatewayURLTemplate string `envconfig:"SUPATYPE_MCP_GATEWAY_URL_TEMPLATE"`

	// UsageURL is where tool call counts are posted. Empty means counts are only logged.
	UsageURL string `envconfig:"SUPATYPE_MCP_USAGE_URL"`
	// UsageToken is the bearer token for UsageURL, and for StatusURLTemplate.
	UsageToken string `envconfig:"SUPATYPE_MCP_USAGE_TOKEN"`
	// StatusURLTemplate is where a project's lifecycle status is read, with
	// {tenant}, for header tenancy (Cloud). It is asked only when a project's
	// gateway refuses a connection, to tell a paused project from an unreachable
	// gateway. Empty means a refused gateway is reported as unreachable, never as
	// paused.
	StatusURLTemplate string `envconfig:"SUPATYPE_MCP_STATUS_URL_TEMPLATE"`

	// Listen is the address the service listens on.
	Listen string `envconfig:"SUPATYPE_MCP_LISTEN" default:":8090"`
	// GatewayKey is the fixed project's MCP gateway key (internal/mcpproof), the value its gateway
	// holds as the same variable. Every call to the gateway is proved with it; without it the gateway
	// refuses every MCP token, so fixed tenancy requires it.
	GatewayKey Secret `envconfig:"SUPATYPE_MCP_GATEWAY_KEY"`
	// GatewayMaster is the master each project's key is derived from, for header tenancy (Cloud):
	// 32 bytes, base64url, as the control plane writes it.
	GatewayMaster Secret `envconfig:"SUPATYPE_MCP_GATEWAY_MASTER"`
	// GatewayMasterBytes is GatewayMaster decoded, set by LoadMCP.
	GatewayMasterBytes []byte `ignored:"true"`

	// PlatformResource is the platform MCP's resource URL, the audience its tokens carry
	// (https://mcp.supatype.com/mcp). Platform tenancy only.
	PlatformResource string `envconfig:"SUPATYPE_MCP_PLATFORM_RESOURCE"`
	// PlatformIssuer is the issuer of the platform's tokens (https://api.supatype.com/auth/v1), and the
	// authorization server the protected resource metadata names. Platform tenancy only.
	PlatformIssuer string `envconfig:"SUPATYPE_MCP_PLATFORM_ISSUER"`
	// ControlPlaneURL is the control plane's internal base URL, where /internal/mcp/account routes are.
	// Platform tenancy only.
	ControlPlaneURL string `envconfig:"SUPATYPE_MCP_CONTROL_PLANE_URL"`
	// PlatformProofKey is the key every control plane call is proved with (internal/mcpproof, tenant
	// "platform"): 32 bytes, base64url. Platform tenancy only.
	PlatformProofKey Secret `envconfig:"SUPATYPE_MCP_PLATFORM_PROOF_KEY"`

	// MaxConcurrentCalls caps tool calls in flight per project. A call over the
	// cap is refused at once rather than queued.
	MaxConcurrentCalls int `envconfig:"SUPATYPE_MCP_MAX_CONCURRENT_CALLS" default:"8"`

	// AppMaxCallsPerUser caps one end user's app MCP tool calls in flight, per replica.
	AppMaxCallsPerUser int `envconfig:"SUPATYPE_MCP_APP_MAX_CALLS_PER_USER" default:"2"`
	// AppCallsPerUserPerMinute caps one end user's app MCP tool calls a minute, per replica.
	AppCallsPerUserPerMinute int `envconfig:"SUPATYPE_MCP_APP_CALLS_PER_USER_PER_MINUTE" default:"60"`
	// AppMaxCallsPerProject caps a project's app MCP tool calls in flight across its users, per replica.
	AppMaxCallsPerProject int `envconfig:"SUPATYPE_MCP_APP_MAX_CALLS_PER_PROJECT" default:"64"`

	// AppMaxCallsPerUserCeiling is the most in-flight calls per user a project's own mcp_app.limits may ask for.
	AppMaxCallsPerUserCeiling int `envconfig:"SUPATYPE_MCP_APP_MAX_CALLS_PER_USER_CEILING" default:"4"`
	// AppCallsPerUserPerMinuteCeiling is the most calls a minute per user a project may ask for.
	AppCallsPerUserPerMinuteCeiling int `envconfig:"SUPATYPE_MCP_APP_CALLS_PER_USER_PER_MINUTE_CEILING" default:"300"`
	// AppMaxCallsPerProjectCeiling is the most in-flight calls per project a project may ask for.
	AppMaxCallsPerProjectCeiling int `envconfig:"SUPATYPE_MCP_APP_MAX_CALLS_PER_PROJECT_CEILING" default:"64"`
}

// LoadMCP parses and checks the MCP service settings from the environment.
func LoadMCP() (*MCP, error) {
	var cfg MCP
	if err := envparse.Process("", &cfg); err != nil {
		return nil, err
	}
	cfg.trim()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *MCP) trim() {
	c.Tenancy = strings.TrimSpace(c.Tenancy)
	c.ProjectRef = strings.TrimSpace(c.ProjectRef)
	c.PublicURL = trimURL(c.PublicURL)
	c.GatewayURL = trimURL(c.GatewayURL)
	c.OriginTemplate = trimURL(c.OriginTemplate)
	c.GatewayURLTemplate = trimURL(c.GatewayURLTemplate)
	c.UsageURL = strings.TrimSpace(c.UsageURL)
	c.UsageToken = strings.TrimSpace(c.UsageToken)
	c.StatusURLTemplate = trimURL(c.StatusURLTemplate)
	c.PlatformResource = trimURL(c.PlatformResource)
	c.PlatformIssuer = trimURL(c.PlatformIssuer)
	c.ControlPlaneURL = trimURL(c.ControlPlaneURL)
	c.Listen = strings.TrimSpace(c.Listen)
	if c.Tenancy == "" {
		c.Tenancy = MCPTenancyFixed
	}
	if c.Listen == "" {
		c.Listen = mcpDefaultListen
	}
}

func trimURL(raw string) string { return strings.TrimRight(strings.TrimSpace(raw), "/") }

func (c *MCP) validate() error {
	var err error
	switch c.Tenancy {
	case MCPTenancyFixed:
		err = c.validateFixed()
	case MCPTenancyHeader:
		err = c.validateHeader()
	case MCPTenancyPlatform:
		err = c.validatePlatform()
	default:
		err = fmt.Errorf("SUPATYPE_MCP_TENANCY %q must be %q, %q or %q", c.Tenancy, MCPTenancyFixed, MCPTenancyHeader, MCPTenancyPlatform)
	}
	if err != nil {
		return err
	}
	if err := c.validateUsage(); err != nil {
		return err
	}
	if c.MaxConcurrentCalls < 1 {
		return errors.New("SUPATYPE_MCP_MAX_CONCURRENT_CALLS must be at least 1")
	}
	return c.validateAppLimits()
}

func (c *MCP) validateFixed() error {
	for _, o := range strings.FieldsFunc(c.AllowedOrigins, func(r rune) bool { return r == ',' || r == ' ' }) {
		if err := validateHTTPURL("SUPATYPE_MCP_ALLOWED_ORIGINS", trimURL(o)); err != nil {
			return err
		}
	}
	if c.ProjectRef == "" {
		return errors.New("SUPATYPE_MCP_PROJECT_REF is required when SUPATYPE_MCP_TENANCY is fixed")
	}
	if err := validateHTTPURL("SUPATYPE_MCP_PUBLIC_URL", c.PublicURL); err != nil {
		return err
	}
	if err := validateHTTPURL("SUPATYPE_MCP_GATEWAY_URL", c.GatewayURL); err != nil {
		return err
	}
	if strings.TrimSpace(c.GatewayKey.Reveal()) == "" {
		return errors.New("SUPATYPE_MCP_GATEWAY_KEY is required when SUPATYPE_MCP_TENANCY is fixed: the gateway accepts MCP tokens only on calls proved with it")
	}
	return nil
}

func (c *MCP) validateHeader() error {
	if err := validateTemplate("SUPATYPE_MCP_ORIGIN_TEMPLATE", c.OriginTemplate); err != nil {
		return err
	}
	if err := validateTemplate("SUPATYPE_MCP_GATEWAY_URL_TEMPLATE", c.GatewayURLTemplate); err != nil {
		return err
	}
	master, err := mcpproof.DecodeMaster(c.GatewayMaster.Reveal())
	if err != nil {
		return fmt.Errorf("SUPATYPE_MCP_GATEWAY_MASTER is required when SUPATYPE_MCP_TENANCY is header: %w", err)
	}
	c.GatewayMasterBytes = master
	return nil
}

func (c *MCP) validatePlatform() error {
	if err := validateHTTPURL("SUPATYPE_MCP_PLATFORM_RESOURCE", c.PlatformResource); err != nil {
		return err
	}
	if u, err := url.Parse(c.PlatformResource); err != nil || u.Path != mcpPlatformResourcePath {
		return fmt.Errorf("SUPATYPE_MCP_PLATFORM_RESOURCE %q must end in %s, where the platform MCP is served", c.PlatformResource, mcpPlatformResourcePath)
	}
	if err := validateHTTPURL("SUPATYPE_MCP_PLATFORM_ISSUER", c.PlatformIssuer); err != nil {
		return err
	}
	if err := validateHTTPURL("SUPATYPE_MCP_CONTROL_PLANE_URL", c.ControlPlaneURL); err != nil {
		return err
	}
	if _, err := mcpproof.DecodeMaster(c.PlatformProofKey.Reveal()); err != nil {
		return errors.New("SUPATYPE_MCP_PLATFORM_PROOF_KEY is required when SUPATYPE_MCP_TENANCY is platform, and must be 32 bytes, base64url encoded")
	}
	return nil
}

func (c *MCP) validateUsage() error {
	if err := c.validateStatus(); err != nil {
		return err
	}
	if c.UsageURL == "" {
		return nil
	}
	if err := validateHTTPURL("SUPATYPE_MCP_USAGE_URL", c.UsageURL); err != nil {
		return err
	}
	if c.UsageToken == "" {
		return errors.New("SUPATYPE_MCP_USAGE_TOKEN is required when SUPATYPE_MCP_USAGE_URL is set")
	}
	return nil
}

// validateStatus checks the project status template, which is optional and
// needs the bearer to be of any use.
func (c *MCP) validateStatus() error {
	if c.StatusURLTemplate == "" {
		return nil
	}
	if err := validateTemplate("SUPATYPE_MCP_STATUS_URL_TEMPLATE", c.StatusURLTemplate); err != nil {
		return err
	}
	if c.UsageToken == "" {
		return errors.New("SUPATYPE_MCP_USAGE_TOKEN is required when SUPATYPE_MCP_STATUS_URL_TEMPLATE is set")
	}
	return nil
}

// validateTemplate checks a template names the project and is a usable URL
// once a reference is put in it.
func validateTemplate(name, template string) error {
	if !strings.Contains(template, mcpTenantPlaceholder) {
		return fmt.Errorf("%s %q must contain %s", name, template, mcpTenantPlaceholder)
	}
	return validateHTTPURL(name, strings.ReplaceAll(template, mcpTenantPlaceholder, "example"))
}

func validateHTTPURL(name, raw string) error {
	if raw == "" {
		return fmt.Errorf("%s is required", name)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s %q must be an absolute http(s) URL with no query or fragment", name, raw)
	}
	return nil
}

// validateAppLimits checks the app MCP caps and ceilings are at least 1 (a cap of 0 would refuse
// every call). A default above its ceiling raises the ceiling to the default and warns, so a
// deployment that already sets a larger default keeps working as it did before ceilings existed.
func (c *MCP) validateAppLimits() error {
	for _, l := range []struct {
		name, ceilingName string
		value             int
		ceiling           *int
	}{
		{"SUPATYPE_MCP_APP_MAX_CALLS_PER_USER", "SUPATYPE_MCP_APP_MAX_CALLS_PER_USER_CEILING", c.AppMaxCallsPerUser, &c.AppMaxCallsPerUserCeiling},
		{"SUPATYPE_MCP_APP_CALLS_PER_USER_PER_MINUTE", "SUPATYPE_MCP_APP_CALLS_PER_USER_PER_MINUTE_CEILING", c.AppCallsPerUserPerMinute, &c.AppCallsPerUserPerMinuteCeiling},
		{"SUPATYPE_MCP_APP_MAX_CALLS_PER_PROJECT", "SUPATYPE_MCP_APP_MAX_CALLS_PER_PROJECT_CEILING", c.AppMaxCallsPerProject, &c.AppMaxCallsPerProjectCeiling},
	} {
		if l.value < 1 {
			return fmt.Errorf("%s must be at least 1", l.name)
		}
		if *l.ceiling < 1 {
			return fmt.Errorf("%s must be at least 1", l.ceilingName)
		}
		if l.value > *l.ceiling {
			logrus.Warnf("%s (%d) is above %s (%d): raising the ceiling to %d so the setting keeps working; set the ceiling explicitly to silence this", l.name, l.value, l.ceilingName, *l.ceiling, l.value)
			*l.ceiling = l.value
		}
	}
	return nil
}
