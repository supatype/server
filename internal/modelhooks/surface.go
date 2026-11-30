package modelhooks

import (
	"context"
	"net/http"
)

// The gateway marks a request it forwards for an app MCP caller with these two headers, so app logic
// can tell an agent's write from a person's. A hook is called by this server, not by the caller, so
// the marks reach it only if the call carries them on.
const (
	viaHeader       = "X-Supatype-Via"
	mcpClientHeader = "X-Supatype-Mcp-Client"
	viaMCP          = "mcp"
)

type surfaceKey struct{}

// surface is what a hook is told about how the write reached the API.
type surface struct{ via, client string }

// withSurface keeps the MCP marks of req on the context the hook calls are made with. Only the value
// the gateway sets counts: it strips whatever a caller sent before it adds its own (gateway
// tokenGuard), and anything else is ignored here too.
func withSurface(req *http.Request) *http.Request {
	if req.Header.Get(viaHeader) != viaMCP {
		return req
	}
	s := surface{via: viaMCP, client: req.Header.Get(mcpClientHeader)}
	return req.WithContext(context.WithValue(req.Context(), surfaceKey{}, s))
}

// markSurface sets the marks on a hook call, when the write that caused it had them.
func markSurface(ctx context.Context, hookReq *http.Request) {
	s, ok := ctx.Value(surfaceKey{}).(surface)
	if !ok {
		return
	}
	hookReq.Header.Set(viaHeader, s.via)
	if s.client != "" {
		hookReq.Header.Set(mcpClientHeader, s.client)
	}
}
