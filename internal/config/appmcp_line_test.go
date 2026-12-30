package config

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestAppMCPLineDefaults(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := AppMCPLine{Rest: 8, Functions: 64, Transactions: 3, PerUser: 10, WaitingPerUser: 20, MaxWaiting: 100}
	if got := cfg.AppMCPLine(); got != want {
		t.Errorf("line = %+v, want %+v", got, want)
	}
	if got := (&Config{}).AppMCPLine(); got != want {
		t.Errorf("a Config built in code: %+v, want %+v", got, want)
	}
}

// The defaults are spelled in struct tags, which cannot name a constant.
func TestAppMCPLineDefaultTagsMatchTheNamedConstants(t *testing.T) {
	for field, want := range map[string]int{
		"AppMCPRestCalls": DefaultAppMCPRestCalls, "AppMCPFunctionCalls": DefaultAppMCPFunctionCalls,
		"AppMCPCallsPerUser": DefaultAppMCPCallsPerUser, "AppMCPWaitingPerUser": DefaultAppMCPWaitingPerUser,
		"AppMCPMaxWaiting": DefaultAppMCPMaxWaiting, "DataPoolMaxConns": defaultDataPoolMaxConns,
	} {
		f, ok := reflect.TypeOf(Config{}).FieldByName(field)
		if !ok || f.Tag.Get("default") != strconv.Itoa(want) {
			t.Errorf("%s: tag %q, constant %d", field, f.Tag.Get("default"), want)
		}
	}
}

func TestTheTransactionLaneLeavesAConnectionWhereThereIsMoreThanOne(t *testing.T) {
	for pool, want := range map[int]int{1: 1, 2: 1, 4: 3, 10: 9} {
		if got := (&Config{DataPoolMaxConns: pool}).AppMCPLine().Transactions; got != want {
			t.Errorf("a pool of %d gives a lane of %d, want %d", pool, got, want)
		}
	}
}

func TestAppMCPLineSettingsAreReadAndCheckedAtLeastOne(t *testing.T) {
	for _, name := range []string{
		"SUPATYPE_APP_MCP_REST_CALLS", "SUPATYPE_APP_MCP_FUNCTION_CALLS", "SUPATYPE_APP_MCP_CALLS_PER_USER",
		"SUPATYPE_APP_MCP_WAITING_PER_USER", "SUPATYPE_APP_MCP_MAX_WAITING",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "1")
			if _, err := Load(); err != nil {
				t.Fatal(err)
			}
			t.Setenv(name, "0")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("err = %v, want it to name %s", err, name)
			}
		})
	}
	t.Setenv("SUPATYPE_APP_MCP_REST_CALLS", "1")
	if cfg, err := Load(); err != nil || cfg.AppMCPLine().Rest != 1 {
		t.Errorf("one PostgREST call at once was not read: %v", err)
	}
}

func TestLoadMCPLineCaps(t *testing.T) {
	mcpEnv(t, fixedEnv())
	cfg, err := LoadMCP()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AppLineMaxCallsPerUser != 40 || cfg.AppLineMaxCallsPerProject != 128 {
		t.Errorf("line caps = %d a user and %d a project, want 40 and 128", cfg.AppLineMaxCallsPerUser, cfg.AppLineMaxCallsPerProject)
	}
	for _, name := range []string{"SUPATYPE_MCP_APP_LINE_MAX_CALLS_PER_USER", "SUPATYPE_MCP_APP_LINE_MAX_CALLS_PER_PROJECT"} {
		mcpEnv(t, with(fixedEnv(), name, "0"))
		if _, err := LoadMCP(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=0: err = %v, want it named", name, err)
		}
	}
}
