package config

import "fmt"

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

func orDefault(n, def int) int {
	if n < 1 {
		return def
	}
	return n
}

// validateAppMCPLine refuses a line that would run or hold nothing.
func (c *Config) validateAppMCPLine() error {
	for _, v := range []struct {
		name  string
		value int
	}{
		{"SUPATYPE_APP_MCP_REST_CALLS", c.AppMCPRestCalls},
		{"SUPATYPE_APP_MCP_FUNCTION_CALLS", c.AppMCPFunctionCalls},
		{"SUPATYPE_APP_MCP_CALLS_PER_USER", c.AppMCPCallsPerUser},
		{"SUPATYPE_APP_MCP_WAITING_PER_USER", c.AppMCPWaitingPerUser},
		{"SUPATYPE_APP_MCP_MAX_WAITING", c.AppMCPMaxWaiting},
	} {
		if v.value < 1 {
			return fmt.Errorf("config: %s must be at least 1, got %d", v.name, v.value)
		}
	}
	return nil
}
