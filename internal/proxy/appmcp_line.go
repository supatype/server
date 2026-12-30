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
	// AppMCPLineShortWait is the longest a call waits when its MCP did not say it allows for a wait. One from
	// before the line stops listening at 15 seconds, and the work may take 13 of them.
	AppMCPLineShortWait = time.Second
	// AppMCPLineWaitHeader is how the MCP says how many seconds of waiting its timeout allows for. Nothing
	// vouches for it, and nothing needs to: it only lets a call wait longer, and never past AppMCPLineWait.
	AppMCPLineWaitHeader = "X-Supatype-App-Line-Wait"
	// AppMCPLineRefusedHeader marks an answer as the gateway's own refusal of a call that got no turn. The
	// gateway takes it off whatever an upstream answers, so a function or a database cannot claim it.
	AppMCPLineRefusedHeader = "X-Supatype-App-Line-Refused"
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
