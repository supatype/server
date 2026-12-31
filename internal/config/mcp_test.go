package config

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	logtest "github.com/sirupsen/logrus/hooks/test"
)

// mcpEnv clears every MCP setting and then applies the ones given, so a test
// never picks up a value from the machine it runs on.
func mcpEnv(t *testing.T, set map[string]string) {
	t.Helper()
	for _, name := range []string{
		"SUPATYPE_MCP_TENANCY", "SUPATYPE_MCP_PROJECT_REF", "SUPATYPE_MCP_PUBLIC_URL", "SUPATYPE_MCP_GATEWAY_URL",
		"SUPATYPE_MCP_ORIGIN_TEMPLATE", "SUPATYPE_MCP_GATEWAY_URL_TEMPLATE", "SUPATYPE_MCP_USAGE_URL",
		"SUPATYPE_MCP_USAGE_TOKEN", "SUPATYPE_MCP_STATUS_URL_TEMPLATE", "SUPATYPE_MCP_LISTEN", "SUPATYPE_MCP_MAX_CONCURRENT_CALLS",
		"SUPATYPE_MCP_GATEWAY_KEY", "SUPATYPE_MCP_GATEWAY_MASTER", "SUPATYPE_MCP_APP_MAX_CALLS_PER_USER",
		"SUPATYPE_MCP_APP_CALLS_PER_USER_PER_MINUTE", "SUPATYPE_MCP_APP_MAX_CALLS_PER_PROJECT", "SUPATYPE_MCP_ALLOWED_ORIGINS",
		"SUPATYPE_MCP_APP_MAX_CALLS_PER_USER_CEILING", "SUPATYPE_MCP_APP_CALLS_PER_USER_PER_MINUTE_CEILING", "SUPATYPE_MCP_APP_MAX_CALLS_PER_PROJECT_CEILING",
		"SUPATYPE_MCP_APP_LINE_MAX_CALLS_PER_USER", "SUPATYPE_MCP_APP_LINE_MAX_CALLS_PER_PROJECT",
	} {
		t.Setenv(name, set[name])
	}
}

func fixedEnv() map[string]string {
	return map[string]string{
		"SUPATYPE_MCP_PROJECT_REF": " proj1 ",
		"SUPATYPE_MCP_PUBLIC_URL":  " https://api.example.com/ ",
		"SUPATYPE_MCP_GATEWAY_URL": " http://gateway:8080/ ",
		"SUPATYPE_MCP_GATEWAY_KEY": "self-host-mcp-gateway-key",
	}
}

func headerEnv() map[string]string {
	return map[string]string{
		"SUPATYPE_MCP_TENANCY":              "header",
		"SUPATYPE_MCP_ORIGIN_TEMPLATE":      "https://{tenant}.supatype.io",
		"SUPATYPE_MCP_GATEWAY_URL_TEMPLATE": "http://supatype-server.project-{tenant}.svc.cluster.local:9999",
		// 32 zero bytes, base64url: the shape the control plane writes.
		"SUPATYPE_MCP_GATEWAY_MASTER": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	}
}

func with(base map[string]string, k, v string) map[string]string {
	out := map[string]string{}
	for key, val := range base {
		out[key] = val
	}
	out[k] = v
	return out
}

func TestLoadMCPFixedDefaults(t *testing.T) {
	mcpEnv(t, fixedEnv())
	cfg, err := LoadMCP()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tenancy != MCPTenancyFixed || cfg.ProjectRef != "proj1" || cfg.Listen != ":8090" || cfg.MaxConcurrentCalls != 8 {
		t.Fatalf("cfg = %+v", cfg)
	}
	if cfg.PublicURL != "https://api.example.com" || cfg.GatewayURL != "http://gateway:8080" {
		t.Fatalf("public %q gateway %q: want both trimmed with no trailing slash", cfg.PublicURL, cfg.GatewayURL)
	}
	if cfg.UsageURL != "" {
		t.Fatalf("usage URL = %q, want none", cfg.UsageURL)
	}
}

func TestLoadMCPFixedRequiresItsSettings(t *testing.T) {
	for _, name := range []string{"SUPATYPE_MCP_PROJECT_REF", "SUPATYPE_MCP_PUBLIC_URL", "SUPATYPE_MCP_GATEWAY_URL", "SUPATYPE_MCP_GATEWAY_KEY"} {
		t.Run(name, func(t *testing.T) {
			mcpEnv(t, with(fixedEnv(), name, "  "))
			_, err := LoadMCP()
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("err = %v, want one naming %s", err, name)
			}
		})
	}
}

func TestLoadMCPRejectsBadURLs(t *testing.T) {
	bad := map[string]string{
		"relative":     "gateway:8080",
		"no host":      "http://",
		"wrong scheme": "ftp://gateway",
		"has query":    "http://gateway?x=1",
		"has fragment": "http://gateway#x",
	}
	for _, name := range []string{"SUPATYPE_MCP_PUBLIC_URL", "SUPATYPE_MCP_GATEWAY_URL"} {
		for label, v := range bad {
			t.Run(name+" "+label, func(t *testing.T) {
				mcpEnv(t, with(fixedEnv(), name, v))
				if _, err := LoadMCP(); err == nil {
					t.Fatalf("%s %q must be refused", name, v)
				}
			})
		}
	}
}

func TestLoadMCPHeader(t *testing.T) {
	mcpEnv(t, headerEnv())
	cfg, err := LoadMCP()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tenancy != MCPTenancyHeader || cfg.OriginTemplate != "https://{tenant}.supatype.io" {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestLoadMCPHeaderTemplatesMustNameTheTenant(t *testing.T) {
	cases := map[string]string{
		"SUPATYPE_MCP_ORIGIN_TEMPLATE":      "https://api.supatype.io",
		"SUPATYPE_MCP_GATEWAY_URL_TEMPLATE": "http://gateway:9999",
	}
	for name, v := range cases {
		t.Run(name+" without placeholder", func(t *testing.T) {
			mcpEnv(t, with(headerEnv(), name, v))
			if _, err := LoadMCP(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("err = %v, want one naming %s", err, name)
			}
		})
		t.Run(name+" missing", func(t *testing.T) {
			mcpEnv(t, with(headerEnv(), name, ""))
			if _, err := LoadMCP(); err == nil {
				t.Fatalf("a missing %s must be refused", name)
			}
		})
		t.Run(name+" not a URL", func(t *testing.T) {
			mcpEnv(t, with(headerEnv(), name, "{tenant}"))
			if _, err := LoadMCP(); err == nil {
				t.Fatalf("%s that is not a URL must be refused", name)
			}
		})
	}
}

// Header tenancy proves its gateway calls with keys derived from the master, which must be the
// 32 bytes the control plane writes.
func TestLoadMCPHeaderNeedsTheGatewayMaster(t *testing.T) {
	for label, v := range map[string]string{"missing": "", "not base64url": "!!!", "too short": "AAAA"} {
		t.Run(label, func(t *testing.T) {
			mcpEnv(t, with(headerEnv(), "SUPATYPE_MCP_GATEWAY_MASTER", v))
			if _, err := LoadMCP(); err == nil || !strings.Contains(err.Error(), "SUPATYPE_MCP_GATEWAY_MASTER") {
				t.Fatalf("err = %v, want one naming SUPATYPE_MCP_GATEWAY_MASTER", err)
			}
		})
	}
	mcpEnv(t, headerEnv())
	cfg, err := LoadMCP()
	if err != nil || len(cfg.GatewayMasterBytes) != 32 {
		t.Fatalf("cfg %+v, err %v", cfg, err)
	}
}

func TestLoadMCPRejectsUnknownTenancy(t *testing.T) {
	mcpEnv(t, with(fixedEnv(), "SUPATYPE_MCP_TENANCY", "host"))
	if _, err := LoadMCP(); err == nil || !strings.Contains(err.Error(), "SUPATYPE_MCP_TENANCY") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadMCPUsage(t *testing.T) {
	env := with(fixedEnv(), "SUPATYPE_MCP_USAGE_URL", "http://control-plane:3000/internal/usage/mcp")
	mcpEnv(t, env)
	if _, err := LoadMCP(); err == nil || !strings.Contains(err.Error(), "SUPATYPE_MCP_USAGE_TOKEN") {
		t.Fatalf("a usage URL with no token must be refused, err = %v", err)
	}
	mcpEnv(t, with(env, "SUPATYPE_MCP_USAGE_TOKEN", "s3cret"))
	cfg, err := LoadMCP()
	if err != nil || cfg.UsageURL != "http://control-plane:3000/internal/usage/mcp" || cfg.UsageToken != "s3cret" {
		t.Fatalf("cfg %+v, err %v", cfg, err)
	}
	mcpEnv(t, with(with(env, "SUPATYPE_MCP_USAGE_TOKEN", "s3cret"), "SUPATYPE_MCP_USAGE_URL", "not a url"))
	if _, err := LoadMCP(); err == nil {
		t.Fatal("a usage URL that is not absolute must be refused")
	}
}

func TestLoadMCPMaxConcurrentCalls(t *testing.T) {
	mcpEnv(t, with(fixedEnv(), "SUPATYPE_MCP_MAX_CONCURRENT_CALLS", "3"))
	cfg, err := LoadMCP()
	if err != nil || cfg.MaxConcurrentCalls != 3 {
		t.Fatalf("cfg %+v, err %v", cfg, err)
	}
	mcpEnv(t, with(fixedEnv(), "SUPATYPE_MCP_MAX_CONCURRENT_CALLS", "0"))
	if _, err := LoadMCP(); err == nil {
		t.Fatal("a cap of zero would refuse every call and must be refused")
	}
}

func TestLoadMCPStatusTemplate(t *testing.T) {
	env := with(headerEnv(), "SUPATYPE_MCP_STATUS_URL_TEMPLATE", "http://control-plane:4001/internal/mcp/projects/{tenant}/status/")
	mcpEnv(t, env)
	if _, err := LoadMCP(); err == nil || !strings.Contains(err.Error(), "SUPATYPE_MCP_USAGE_TOKEN") {
		t.Fatalf("a status template with no token must be refused, err = %v", err)
	}
	mcpEnv(t, with(env, "SUPATYPE_MCP_USAGE_TOKEN", "s3cret"))
	cfg, err := LoadMCP()
	if err != nil || cfg.StatusURLTemplate != "http://control-plane:4001/internal/mcp/projects/{tenant}/status" {
		t.Fatalf("cfg %+v, err %v", cfg, err)
	}
	mcpEnv(t, with(with(env, "SUPATYPE_MCP_USAGE_TOKEN", "s3cret"), "SUPATYPE_MCP_STATUS_URL_TEMPLATE", "http://control-plane:4001/status"))
	if _, err := LoadMCP(); err == nil || !strings.Contains(err.Error(), "SUPATYPE_MCP_STATUS_URL_TEMPLATE") {
		t.Fatalf("a status template without the placeholder must be refused, err = %v", err)
	}
}

// The Listen default is spelled in a struct tag, which cannot name a constant, so this pins the two.
func TestMCPListenDefaultTagMatchesTheFallback(t *testing.T) {
	field, ok := reflect.TypeOf(MCP{}).FieldByName("Listen")
	if !ok {
		t.Fatal("MCP has no Listen field")
	}
	if got := field.Tag.Get("default"); got != mcpDefaultListen {
		t.Fatalf("default tag %q, fallback %q: they must agree", got, mcpDefaultListen)
	}
}

func TestLoadMCPRefusesAnUnreadableNumber(t *testing.T) {
	mcpEnv(t, with(fixedEnv(), "SUPATYPE_MCP_MAX_CONCURRENT_CALLS", "eight"))
	_, err := LoadMCP()
	if err == nil || !strings.Contains(err.Error(), "SUPATYPE_MCP_MAX_CONCURRENT_CALLS") {
		t.Fatalf("err = %v, want one naming SUPATYPE_MCP_MAX_CONCURRENT_CALLS", err)
	}
}

func TestLoadMCPAppLimitDefaults(t *testing.T) {
	mcpEnv(t, fixedEnv())
	cfg, err := LoadMCP()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AppMaxCallsPerUser != 2 || cfg.AppCallsPerUserPerMinute != 60 || cfg.AppMaxCallsPerProject != 64 {
		t.Fatalf("app limits = %d in flight and %d a minute per user, %d per project; want 2, 60 and 64",
			cfg.AppMaxCallsPerUser, cfg.AppCallsPerUserPerMinute, cfg.AppMaxCallsPerProject)
	}
}

func TestLoadMCPAppLimitsAreConfigurableAndCheckedAtLeastOne(t *testing.T) {
	names := []string{
		"SUPATYPE_MCP_APP_MAX_CALLS_PER_USER", "SUPATYPE_MCP_APP_CALLS_PER_USER_PER_MINUTE", "SUPATYPE_MCP_APP_MAX_CALLS_PER_PROJECT", "SUPATYPE_MCP_ALLOWED_ORIGINS",
		"SUPATYPE_MCP_APP_MAX_CALLS_PER_USER_CEILING", "SUPATYPE_MCP_APP_CALLS_PER_USER_PER_MINUTE_CEILING", "SUPATYPE_MCP_APP_MAX_CALLS_PER_PROJECT_CEILING",
	}
	env := fixedEnv()
	env[names[0]], env[names[1]], env[names[2]] = "3", "10", "5"
	mcpEnv(t, env)
	cfg, err := LoadMCP()
	if err != nil || cfg.AppMaxCallsPerUser != 3 || cfg.AppCallsPerUserPerMinute != 10 || cfg.AppMaxCallsPerProject != 5 {
		t.Fatalf("cfg = %+v, err %v", cfg, err)
	}
	for _, name := range names {
		mcpEnv(t, with(fixedEnv(), name, "0"))
		if _, err := LoadMCP(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=0: err = %v, want it named", name, err)
		}
	}
}

func TestLoadMCPAllowedOrigins(t *testing.T) {
	mcpEnv(t, with(fixedEnv(), "SUPATYPE_MCP_ALLOWED_ORIGINS", "https://api.acme.com, https://b.example/"))
	cfg, err := LoadMCP()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AllowedOrigins == "" {
		t.Fatal("allowed origins were dropped")
	}
	mcpEnv(t, with(fixedEnv(), "SUPATYPE_MCP_ALLOWED_ORIGINS", "not-a-url"))
	if _, err := LoadMCP(); err == nil {
		t.Fatal("a malformed origin must be refused")
	}
}

func TestLoadMCPAppCeilingDefaultsAreTheNamedConstants(t *testing.T) {
	mcpEnv(t, fixedEnv())
	cfg, err := LoadMCP()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AppMaxCallsPerUserCeiling != MCPDefaultAppCeilingCallsPerUser ||
		cfg.AppCallsPerUserPerMinuteCeiling != MCPDefaultAppCeilingCallsPerUserPerMinute ||
		cfg.AppMaxCallsPerProjectCeiling != MCPDefaultAppCeilingCallsPerProject {
		t.Fatalf("ceilings = %d, %d, %d; want the named constants", cfg.AppMaxCallsPerUserCeiling,
			cfg.AppCallsPerUserPerMinuteCeiling, cfg.AppMaxCallsPerProjectCeiling)
	}
	if cfg.AppMaxCallsPerUserCeiling != 4 || cfg.AppCallsPerUserPerMinuteCeiling != 300 || cfg.AppMaxCallsPerProjectCeiling != 64 {
		t.Fatalf("ceilings = %+v, want 4, 300 and 64", cfg)
	}
}

func TestLoadMCPAppCeilingsAreChecked(t *testing.T) {
	ceilings := []string{
		"SUPATYPE_MCP_APP_MAX_CALLS_PER_USER_CEILING", "SUPATYPE_MCP_APP_CALLS_PER_USER_PER_MINUTE_CEILING", "SUPATYPE_MCP_APP_MAX_CALLS_PER_PROJECT_CEILING",
	}
	for _, name := range ceilings {
		mcpEnv(t, with(fixedEnv(), name, "0"))
		if _, err := LoadMCP(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=0: err = %v, want it named", name, err)
		}
	}
}

func TestLoadMCPADefaultAboveItsCeilingRaisesTheCeilingAndWarnsOnce(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	env := with(fixedEnv(), "SUPATYPE_MCP_APP_MAX_CALLS_PER_USER", "5")
	env["SUPATYPE_MCP_APP_CALLS_PER_USER_PER_MINUTE"] = "500"
	mcpEnv(t, env)
	cfg, err := LoadMCP()
	if err != nil {
		t.Fatalf("an existing setting above the new ceiling must still start: %v", err)
	}
	if cfg.AppMaxCallsPerUserCeiling != 5 || cfg.AppCallsPerUserPerMinuteCeiling != 500 || cfg.AppMaxCallsPerProjectCeiling != 64 {
		t.Fatalf("ceilings = %d, %d, %d; want 5, 500 and 64", cfg.AppMaxCallsPerUserCeiling, cfg.AppCallsPerUserPerMinuteCeiling, cfg.AppMaxCallsPerProjectCeiling)
	}
	var warned []string
	for _, e := range hook.AllEntries() {
		warned = append(warned, e.Message)
	}
	if len(warned) != 2 || !strings.Contains(warned[0], "SUPATYPE_MCP_APP_MAX_CALLS_PER_USER_CEILING") || !strings.Contains(warned[0], "SUPATYPE_MCP_APP_MAX_CALLS_PER_USER ") {
		t.Fatalf("warnings = %q, want one per raised ceiling, each naming both envs", warned)
	}
}

// The ceiling defaults are spelled in struct tags, which cannot name a constant.
func TestAppCeilingDefaultTagsMatchTheNamedConstants(t *testing.T) {
	for field, want := range map[string]int{
		"AppMaxCallsPerUserCeiling":       MCPDefaultAppCeilingCallsPerUser,
		"AppCallsPerUserPerMinuteCeiling": MCPDefaultAppCeilingCallsPerUserPerMinute,
		"AppMaxCallsPerProjectCeiling":    MCPDefaultAppCeilingCallsPerProject,
	} {
		f, ok := reflect.TypeOf(MCP{}).FieldByName(field)
		if !ok || f.Tag.Get("default") != strconv.Itoa(want) {
			t.Errorf("%s: tag %q, constant %d", field, f.Tag.Get("default"), want)
		}
	}
}
