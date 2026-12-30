package proxy

import "time"

// What the gateway and the app MCP agree on about the line app MCP calls wait in at the gateway
// (internal/gateway/appmcp_line.go). The two roll out apart, so the gateway says it has one.

const (
	// AppMCPLineVersion is the line this gateway keeps, as /app-mcp/models answers it.
	AppMCPLineVersion = 1
	// AppMCPLineWait is the longest a call waits for its turn. It is a constant and not a setting because
	// the MCP's own timeout has to allow for it on top of the work.
	AppMCPLineWait = 5 * time.Second
	// CodeTooManyCalls is the error code of a call the line refused, always with status 429.
	CodeTooManyCalls = "too_many_calls"
)

// AppMCPLine is the `line` of the /app-mcp/models answer. A gateway with no line leaves it out, and the
// MCP then keeps its own in-flight caps, which such a gateway relies on.
type AppMCPLine struct {
	Version int `json:"version"`
}

// Kept reports whether the gateway keeps a line.
func (l AppMCPLine) Kept() bool { return l.Version >= 1 }
