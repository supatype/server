package config

import (
	"strings"
	"testing"
)

var platformEnvNames = []string{
	"SUPATYPE_MCP_PLATFORM_RESOURCE", "SUPATYPE_MCP_PLATFORM_ISSUER", "SUPATYPE_MCP_CONTROL_PLANE_URL", "SUPATYPE_MCP_PLATFORM_PROOF_KEY",
}

// platformEnv applies the platform settings on top of a cleared MCP environment.
func platformEnv(t *testing.T, set map[string]string) {
	t.Helper()
	for _, name := range platformEnvNames {
		t.Setenv(name, set[name])
	}
	mcpEnv(t, set)
}

func platformSettings() map[string]string {
	return map[string]string{
		"SUPATYPE_MCP_TENANCY":            "platform",
		"SUPATYPE_MCP_PLATFORM_RESOURCE":  " https://mcp.supatype.com/mcp/ ",
		"SUPATYPE_MCP_PLATFORM_ISSUER":    "https://api.supatype.com/auth/v1/",
		"SUPATYPE_MCP_CONTROL_PLANE_URL":  "http://control-plane:4001/",
		"SUPATYPE_MCP_PLATFORM_PROOF_KEY": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	}
}

func TestLoadMCPPlatform(t *testing.T) {
	platformEnv(t, platformSettings())
	cfg, err := LoadPlatformMCP()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Resource != "https://mcp.supatype.com/mcp" ||
		cfg.Issuer != "https://api.supatype.com/auth/v1" || cfg.ControlPlaneURL != "http://control-plane:4001" {
		t.Fatalf("cfg = %+v: want the URLs trimmed with no trailing slash", cfg)
	}
	if cfg.ProofKey.Reveal() == "" {
		t.Fatal("proof key not read")
	}
}

// Platform tenancy holds no project, no JWT secret and no gateway key, so none of those is required.
func TestLoadMCPPlatformNeedsNoProjectSettings(t *testing.T) {
	platformEnv(t, platformSettings())
	if _, err := LoadPlatformMCP(); err != nil {
		t.Fatalf("err = %v, want none with no project ref, gateway or key", err)
	}
}

func TestLoadMCPPlatformRequiresItsSettings(t *testing.T) {
	for _, name := range platformEnvNames {
		t.Run(name, func(t *testing.T) {
			platformEnv(t, with(platformSettings(), name, "  "))
			if _, err := LoadPlatformMCP(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("err = %v, want one naming %s", err, name)
			}
		})
	}
}

func TestLoadMCPPlatformRejectsBadValues(t *testing.T) {
	bad := map[string]map[string]string{
		"SUPATYPE_MCP_PLATFORM_RESOURCE":  {"relative": "mcp.supatype.com/mcp", "has query": "https://mcp.supatype.com/mcp?x=1", "wrong path": "https://mcp.supatype.com/other", "no path": "https://mcp.supatype.com"},
		"SUPATYPE_MCP_PLATFORM_ISSUER":    {"relative": "api.supatype.com", "wrong scheme": "ftp://api.supatype.com"},
		"SUPATYPE_MCP_CONTROL_PLANE_URL":  {"relative": "control-plane:4001", "has fragment": "http://cp#x"},
		"SUPATYPE_MCP_PLATFORM_PROOF_KEY": {"not base64url": "!!!", "too short": "AAAA", "too long": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
	}
	for name, values := range bad {
		for label, v := range values {
			t.Run(name+" "+label, func(t *testing.T) {
				platformEnv(t, with(platformSettings(), name, v))
				if _, err := LoadPlatformMCP(); err == nil {
					t.Fatalf("%s %q must be refused", name, v)
				}
			})
		}
	}
}

func TestLoadMCPPlatformChecksItsCap(t *testing.T) {
	platformEnv(t, with(platformSettings(), "SUPATYPE_MCP_MAX_CONCURRENT_CALLS", "0"))
	if _, err := LoadPlatformMCP(); err == nil {
		t.Fatal("a cap of zero must be refused")
	}
}

func TestMCPTenancyReadsTheDeploymentKind(t *testing.T) {
	for set, want := range map[string]string{"": MCPTenancyFixed, "  ": MCPTenancyFixed, "header": MCPTenancyHeader, " platform ": MCPTenancyPlatform} {
		t.Setenv("SUPATYPE_MCP_TENANCY", set)
		if got := MCPTenancy(); got != want {
			t.Errorf("tenancy %q = %q; want %q", set, got, want)
		}
	}
}

// The project loader does not take platform tenancy: the platform has its own settings and none of
// the project ones, so it must not pass through the project's checks.
func TestLoadMCPRefusesPlatformTenancy(t *testing.T) {
	platformEnv(t, platformSettings())
	if _, err := LoadMCP(); err == nil {
		t.Fatal("LoadMCP must not accept platform tenancy")
	}
}

func TestLoadMCPPlatformRefusesAnUnreadableNumber(t *testing.T) {
	platformEnv(t, with(platformSettings(), "SUPATYPE_MCP_MAX_CONCURRENT_CALLS", "eight"))
	if _, err := LoadPlatformMCP(); err == nil || !strings.Contains(err.Error(), "SUPATYPE_MCP_MAX_CONCURRENT_CALLS") {
		t.Fatalf("err = %v, want one naming SUPATYPE_MCP_MAX_CONCURRENT_CALLS", err)
	}
}

func TestLoadMCPPlatformListen(t *testing.T) {
	for set, want := range map[string]string{"": ":8090", "  ": ":8090", " :9000 ": ":9000"} {
		platformEnv(t, with(platformSettings(), "SUPATYPE_MCP_LISTEN", set))
		cfg, err := LoadPlatformMCP()
		if err != nil || cfg.Listen != want {
			t.Errorf("listen %q = %v, %v; want %q", set, cfg, err, want)
		}
	}
}

func TestLoadMCPPlatformUsage(t *testing.T) {
	platformEnv(t, platformSettings())
	cfg, err := LoadPlatformMCP()
	if err != nil || cfg.UsageURL != "" {
		t.Fatalf("with no usage URL: cfg %+v, err %v; want counts only logged", cfg, err)
	}
	platformEnv(t, with(with(platformSettings(), "SUPATYPE_MCP_USAGE_URL", " http://control-plane:4001/internal/usage/mcp/ "), "SUPATYPE_MCP_USAGE_TOKEN", "usage-token"))
	cfg, err = LoadPlatformMCP()
	if err != nil || cfg.UsageURL != "http://control-plane:4001/internal/usage/mcp" || cfg.UsageToken.Reveal() != "usage-token" {
		t.Fatalf("cfg %+v, err %v; want the URL trimmed and the token read", cfg, err)
	}
}

func TestLoadMCPPlatformUsageNeedsItsTokenAndAURL(t *testing.T) {
	for label, set := range map[string]map[string]string{
		"no token":  with(platformSettings(), "SUPATYPE_MCP_USAGE_URL", "http://control-plane:4001/internal/usage/mcp"),
		"bad URL":   with(with(platformSettings(), "SUPATYPE_MCP_USAGE_URL", "control-plane"), "SUPATYPE_MCP_USAGE_TOKEN", "t"),
		"blank key": with(with(platformSettings(), "SUPATYPE_MCP_USAGE_URL", "http://cp/u"), "SUPATYPE_MCP_USAGE_TOKEN", "  "),
	} {
		t.Run(label, func(t *testing.T) {
			platformEnv(t, set)
			if _, err := LoadPlatformMCP(); err == nil || !strings.Contains(err.Error(), "SUPATYPE_MCP_USAGE") {
				t.Fatalf("err = %v, want one naming a usage setting", err)
			}
		})
	}
}

func TestLoadMCPPlatformBuilderIsOffUnlessAskedFor(t *testing.T) {
	for set, want := range map[string]bool{"": false, "  ": false, "false": false, "true": true} {
		platformEnv(t, platformSettings())
		t.Setenv("SUPATYPE_MCP_PLATFORM_BUILDER_ENABLED", set)
		cfg, err := LoadPlatformMCP()
		if err != nil || cfg.BuilderEnabled != want {
			t.Errorf("builder %q = %+v, %v; want %v", set, cfg, err, want)
		}
	}
	t.Setenv("SUPATYPE_MCP_PLATFORM_BUILDER_ENABLED", "yeah")
	if _, err := LoadPlatformMCP(); err == nil || !strings.Contains(err.Error(), "SUPATYPE_MCP_PLATFORM_BUILDER_ENABLED") {
		t.Errorf("err = %v, want one naming the setting", err)
	}
}
