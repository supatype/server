package mcpserver

import (
	"time"

	"github.com/sirupsen/logrus"
)

// Results an audit entry records.
const (
	ResultOK     = "ok"
	ResultDenied = "denied"
	ResultError  = "error"
	// ResultThrottled is a call refused because its project was at its cap.
	ResultThrottled = "throttled"
)

// AuditEntry is one tool call: who made it (the human's sub and the OAuth client
// they authorised, decision B3), what it was, and whose authority it ran with.
type AuditEntry struct {
	Sub        string
	ClientID   string
	Tenant     Tenant
	Tool       string
	ActingMode string
	Duration   time.Duration
	Result     string
	// Surface is the MCP the call was made on. Empty is the Studio MCP.
	Surface Surface
	// Model and Operation say what an app MCP call acted on. Empty on the Studio MCP, whose tool
	// name already says it.
	Model     string
	Operation string
	// Records and Outcomes are set by a bulk call: how many records it held, and what became of each
	// (created or updated), comma separated in request order. Zero and empty for every other call.
	Records  int
	Outcomes string
}

// Auditor records tool calls.
type Auditor interface {
	Record(AuditEntry)
}

// LogAuditor writes one structured log line per tool call.
type LogAuditor struct{ Log logrus.FieldLogger }

// Record logs the entry.
func (l LogAuditor) Record(e AuditEntry) {
	surface := e.Surface
	if surface == "" {
		surface = SurfaceStudio
	}
	fields := logrus.Fields{
		"surface":     string(surface),
		"model":       e.Model,
		"operation":   e.Operation,
		"audit":       "mcp_tool_call",
		"sub":         e.Sub,
		"client_id":   e.ClientID,
		"tenant":      string(e.Tenant),
		"tool":        e.Tool,
		"acting_mode": e.ActingMode,
		"duration_ms": e.Duration.Milliseconds(),
		"result":      e.Result,
	}
	if e.Records > 0 {
		fields["records"], fields["outcomes"] = e.Records, e.Outcomes
	}
	l.Log.WithFields(fields).Info("mcp tool call")
}
