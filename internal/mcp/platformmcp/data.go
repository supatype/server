package platformmcp

import (
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// platformUsage counts a data call on the platform surface, whatever the Count of a project MCP's
// counter would say.
type platformUsage struct{ counts mcpserver.SurfaceCounter }

func (p platformUsage) Count(t mcpserver.Tenant) { p.counts.CountSurface(t, mcpserver.SurfacePlatform) }

// dataTools is what the data tools are built from: one relay upstream, one per-project cap and one
// models cache, shared by every server the endpoint offers.
type dataTools struct {
	deps mcpserver.DataDeps
	up   relayUpstream
}

// newDataTools assembles the data tools' dependencies. Usage is nil when nothing counts calls.
func newDataTools(d Deps, cp controlPlane) dataTools {
	up := relayUpstream{cp: cp}
	deps := mcpserver.DataDeps{
		Schema:   mcpserver.GatewaySchemaSource{Upstream: up, Cache: mcpserver.NewModelsCache(0, d.Clock)},
		Audit:    d.Audit,
		Clock:    d.Clock,
		Upstream: up,
		Limit:    mcpserver.NewLimiter[mcpserver.Tenant](d.MaxCallsPerProject),
	}
	if d.Usage != nil {
		deps.Usage = platformUsage{counts: d.Usage}
	}
	return dataTools{deps: deps, up: up}
}

// register adds the data tools to a server. A server for a token that cannot write has no write tools.
func (t dataTools) register(s *sdk.Server, readOnly bool) {
	d := t.deps
	d.ReadOnly = readOnly
	mcpserver.RegisterPlatformDataTools(s, d, callerResolver(t.up))
}
