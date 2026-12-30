package config

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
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

var lineSettings = map[string]func(AppMCPLine) int{
	"SUPATYPE_APP_MCP_REST_CALLS":       func(l AppMCPLine) int { return l.Rest },
	"SUPATYPE_APP_MCP_FUNCTION_CALLS":   func(l AppMCPLine) int { return l.Functions },
	"SUPATYPE_APP_MCP_CALLS_PER_USER":   func(l AppMCPLine) int { return l.PerUser },
	"SUPATYPE_APP_MCP_WAITING_PER_USER": func(l AppMCPLine) int { return l.WaitingPerUser },
	"SUPATYPE_APP_MCP_MAX_WAITING":      func(l AppMCPLine) int { return l.MaxWaiting },
}

// The gateway serves the project's whole API, so a bad number for the line must not keep it from starting.
func TestABadLineSettingIsReportedAndTheDefaultUsed(t *testing.T) {
	logs := logtest.NewGlobal()
	defer logs.Reset()
	for name, read := range lineSettings {
		for value, want := range map[string]int{
			"1": 1, " 3 ": 3, "": 0, "0": 0, "-1": 0, "abc": 0, "2.5": 0, "99999999999999999999": 0,
		} {
			t.Run(name+"="+value, func(t *testing.T) {
				logs.Reset()
				t.Setenv(name, value)
				cfg, err := Load()
				if err != nil {
					t.Fatalf("the gateway does not start: %v", err)
				}
				bad := want == 0 && value != ""
				if want == 0 {
					want = read((&Config{}).AppMCPLine())
				}
				if got := read(cfg.AppMCPLine()); got != want {
					t.Errorf("%d, want %d", got, want)
				}
				if last := logs.LastEntry(); (last != nil) != bad || bad && (last.Level != logrus.ErrorLevel || !strings.Contains(last.Message, name)) {
					t.Errorf("logged %+v, want an error that names %s: %v", last, name, bad)
				}
			})
		}
	}
}

func TestAShareAsLargeAsTheUsualPoolIsWarnedOf(t *testing.T) {
	logs := logtest.NewGlobal()
	defer logs.Reset()
	for value, warned := range map[string]bool{"9": false, "10": true, "22": true} {
		logs.Reset()
		t.Setenv("SUPATYPE_APP_MCP_REST_CALLS", value)
		if _, err := Load(); err != nil {
			t.Fatal(err)
		}
		if last := logs.LastEntry(); (last != nil) != warned || warned && last.Level != logrus.WarnLevel {
			t.Errorf("%s: logged %+v, want a warning: %v", value, last, warned)
		}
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
