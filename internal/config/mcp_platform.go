package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/supatype/server/internal/envparse"
	"github.com/supatype/server/internal/mcpproof"
)

// mcpPlatformResourcePath is where the platform MCP is mounted, so the resource URL must end in it.
const mcpPlatformResourcePath = "/mcp"

// mcpTenancySetting is the one setting that tells the MCP service which kind of deployment it is,
// read before the settings of that kind are.
type mcpTenancySetting struct {
	Tenancy string `envconfig:"SUPATYPE_MCP_TENANCY" default:"fixed"`
}

// MCPTenancy is the kind of MCP deployment the environment asks for: MCPTenancyFixed,
// MCPTenancyHeader or MCPTenancyPlatform. An unknown value is returned as it is, for the loader of
// the project MCP to refuse.
func MCPTenancy() string {
	var s mcpTenancySetting
	// A string setting cannot fail to parse, so the error envparse could return has nothing to report.
	_ = envparse.Process("", &s)
	if t := strings.TrimSpace(s.Tenancy); t != "" {
		return t
	}
	return MCPTenancyFixed
}

// PlatformMCP is the platform MCP's settings (cmd/mcp with SUPATYPE_MCP_TENANCY=platform). It holds
// no JWT secret, no database and no project: it checks a token's claims and sends the token to the
// control plane, which checks the rest.
type PlatformMCP struct {
	// Resource is the platform MCP's resource URL, the audience its tokens carry
	// (https://mcp.supatype.com/mcp).
	Resource string `envconfig:"SUPATYPE_MCP_PLATFORM_RESOURCE"`
	// Issuer is the issuer of the platform's tokens (https://api.supatype.com/auth/v1), and the
	// authorization server the protected resource metadata names.
	Issuer string `envconfig:"SUPATYPE_MCP_PLATFORM_ISSUER"`
	// ControlPlaneURL is the control plane's internal base URL, where /internal/mcp/account routes are.
	ControlPlaneURL string `envconfig:"SUPATYPE_MCP_CONTROL_PLANE_URL"`
	// ProofKey is the key every control plane call is proved with (internal/mcpproof, tenant
	// "platform"): 32 bytes, base64url.
	ProofKey Secret `envconfig:"SUPATYPE_MCP_PLATFORM_PROOF_KEY"`
	// MaxCallsPerAccount caps one token's tool calls in flight. A call over the cap is refused at once
	// rather than queued.
	MaxCallsPerAccount int `envconfig:"SUPATYPE_MCP_MAX_CONCURRENT_CALLS" default:"8"`
	// UsageURL is where data tool call counts are posted, as the project MCP posts its own
	// (SUPATYPE_MCP_USAGE_URL). Empty means counts are only logged.
	UsageURL string `envconfig:"SUPATYPE_MCP_USAGE_URL"`
	// UsageToken is the bearer token for UsageURL.
	UsageToken Secret `envconfig:"SUPATYPE_MCP_USAGE_TOKEN"`
	// BuilderEnabled includes the app builder's tools, instructions and resources. Off unless set to
	// true: no client is shown them.
	BuilderEnabled bool `envconfig:"SUPATYPE_MCP_PLATFORM_BUILDER_ENABLED"`
	// Listen is the address the service listens on.
	Listen string `envconfig:"SUPATYPE_MCP_LISTEN" default:":8090"`
}

// LoadPlatformMCP parses and checks the platform MCP's settings from the environment.
func LoadPlatformMCP() (*PlatformMCP, error) {
	var cfg PlatformMCP
	if err := envparse.Process("", &cfg); err != nil {
		return nil, err
	}
	cfg.Resource = trimURL(cfg.Resource)
	cfg.Issuer = trimURL(cfg.Issuer)
	cfg.ControlPlaneURL = trimURL(cfg.ControlPlaneURL)
	cfg.UsageURL = trimURL(cfg.UsageURL)
	if cfg.Listen = strings.TrimSpace(cfg.Listen); cfg.Listen == "" {
		cfg.Listen = mcpDefaultListen
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *PlatformMCP) validate() error {
	if err := validateHTTPURL("SUPATYPE_MCP_PLATFORM_RESOURCE", c.Resource); err != nil {
		return err
	}
	if u, err := url.Parse(c.Resource); err != nil || u.Path != mcpPlatformResourcePath {
		return fmt.Errorf("SUPATYPE_MCP_PLATFORM_RESOURCE %q must end in %s, where the platform MCP is served", c.Resource, mcpPlatformResourcePath)
	}
	if err := validateHTTPURL("SUPATYPE_MCP_PLATFORM_ISSUER", c.Issuer); err != nil {
		return err
	}
	if err := validateHTTPURL("SUPATYPE_MCP_CONTROL_PLANE_URL", c.ControlPlaneURL); err != nil {
		return err
	}
	if _, err := mcpproof.DecodeMaster(c.ProofKey.Reveal()); err != nil {
		return errors.New("SUPATYPE_MCP_PLATFORM_PROOF_KEY is required when SUPATYPE_MCP_TENANCY is platform, and must be 32 bytes, base64url encoded")
	}
	if err := c.validateUsage(); err != nil {
		return err
	}
	if c.MaxCallsPerAccount < 1 {
		return errors.New("SUPATYPE_MCP_MAX_CONCURRENT_CALLS must be at least 1")
	}
	return nil
}

// validateUsage checks the usage settings together: counts are posted only with a URL, and a URL
// needs the token that authorises the post.
func (c *PlatformMCP) validateUsage() error {
	if c.UsageURL == "" {
		return nil
	}
	if err := validateHTTPURL("SUPATYPE_MCP_USAGE_URL", c.UsageURL); err != nil {
		return err
	}
	if strings.TrimSpace(c.UsageToken.Reveal()) == "" {
		return errors.New("SUPATYPE_MCP_USAGE_TOKEN is required when SUPATYPE_MCP_USAGE_URL is set")
	}
	return nil
}
