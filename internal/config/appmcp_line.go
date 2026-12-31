package config

import (
	"os"
	"strconv"
	"strings"

	"github.com/sirupsen/logrus"
)

// The line app MCP calls wait in at the gateway, until the operator changes the variables. The
// envconfig tags in Config spell the same values, since a tag cannot name a constant; a test holds them
// together.
const (
	DefaultAppMCPRestCalls      = 8
	DefaultAppMCPFunctionCalls  = 64
	DefaultAppMCPCallsPerUser   = 10
	DefaultAppMCPWaitingPerUser = 20
	DefaultAppMCPMaxWaiting     = 100
	defaultDataPoolMaxConns     = 4
)

// AppMCPLine is how many app MCP calls run and wait at once in this gateway, each counted per lane.
type AppMCPLine struct {
	Rest, Functions, Transactions       int
	PerUser, WaitingPerUser, MaxWaiting int
}

// AppMCPLine reads the line's settings. A Config built in code, which has not been through Load, gets
// the defaults for what it leaves at 0.
//
// The transaction lane has no setting: it is the transaction pool less one connection, which is left for
// the project's own nested writes (POST /nested/v1), or the whole pool when that is one.
func (c *Config) AppMCPLine() AppMCPLine {
	return AppMCPLine{
		Rest:           orDefault(c.AppMCPRestCalls, DefaultAppMCPRestCalls),
		Functions:      orDefault(c.AppMCPFunctionCalls, DefaultAppMCPFunctionCalls),
		Transactions:   max(1, orDefault(c.DataPoolMaxConns, defaultDataPoolMaxConns)-1),
		PerUser:        orDefault(c.AppMCPCallsPerUser, DefaultAppMCPCallsPerUser),
		WaitingPerUser: orDefault(c.AppMCPWaitingPerUser, DefaultAppMCPWaitingPerUser),
		MaxWaiting:     orDefault(c.AppMCPMaxWaiting, DefaultAppMCPMaxWaiting),
	}
}

func orDefault[N ~int](n N, def int) int {
	if n < 1 {
		return def
	}
	return int(n)
}

// LineCount is one setting of the line. The gateway serves the project's whole API, so text that is not a
// number does not keep it from starting: it is read as 0, which checkAppMCPLine reports.
type LineCount int

// Decode implements envconfig.Decoder.
func (n *LineCount) Decode(value string) error {
	v, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		v = 0
	}
	*n = LineCount(v)
	return nil
}

// usualRestPool is PostgREST's own pool (db-pool) where nothing sets it.
const usualRestPool = 10

// checkAppMCPLine puts the default where a setting would run or hold nothing, and says so. It also warns
// of a share that may leave the project's normal API no connection. The size of PostgREST's pool is not known
// here, so a larger one makes the warning harmless.
func (c *Config) checkAppMCPLine() {
	for _, v := range []struct {
		name  string
		text  string
		value *LineCount
		def   LineCount
	}{
		{"SUPATYPE_APP_MCP_REST_CALLS", os.Getenv("SUPATYPE_APP_MCP_REST_CALLS"), &c.AppMCPRestCalls, DefaultAppMCPRestCalls},
		{"SUPATYPE_APP_MCP_FUNCTION_CALLS", os.Getenv("SUPATYPE_APP_MCP_FUNCTION_CALLS"), &c.AppMCPFunctionCalls, DefaultAppMCPFunctionCalls},
		{"SUPATYPE_APP_MCP_CALLS_PER_USER", os.Getenv("SUPATYPE_APP_MCP_CALLS_PER_USER"), &c.AppMCPCallsPerUser, DefaultAppMCPCallsPerUser},
		{"SUPATYPE_APP_MCP_WAITING_PER_USER", os.Getenv("SUPATYPE_APP_MCP_WAITING_PER_USER"), &c.AppMCPWaitingPerUser, DefaultAppMCPWaitingPerUser},
		{"SUPATYPE_APP_MCP_MAX_WAITING", os.Getenv("SUPATYPE_APP_MCP_MAX_WAITING"), &c.AppMCPMaxWaiting, DefaultAppMCPMaxWaiting},
	} {
		if *v.value < 1 {
			logrus.Errorf("config: %s is %q, not a whole number of at least 1, so the default of %d is used", v.name, v.text, v.def)
			*v.value = v.def
		}
	}
	if c.AppMCPRestCalls >= usualRestPool {
		logrus.Warnf("config: SUPATYPE_APP_MCP_REST_CALLS is %d. Keep it below PostgREST's pool (PGRST_DB_POOL, %d where it is not set), or the app MCP can take every connection of the project's API", c.AppMCPRestCalls, usualRestPool)
	}
}
