package gateway

import (
	"net/http"
	"path"
	"strings"

	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
)

// The relayed admission (Phase-15.7 F1 (b)).
//
// The control plane relays a person's platform MCP call to the project with the linked project user's
// token, which has no project session, marked with mcpproof.RelayClaim, and a proof made with the
// tenant's MCP gateway key (the proof the project MCP makes, which only the control plane and the MCP
// hold). The control plane has already checked the person's platform session, so the gateway skips
// the project session check for that one call, and only when all of these hold:
//
//   - the route is one the Studio MCP makes (isMCPRoute), and its path is already in normal form:
//     no dot segment, no escape, no backslash, so what is matched is what any hop will resolve;
//   - the call carries a proof that verifies under this gateway's key for exactly this method,
//     target, tenant, bearer and body (read once and put back, so the upstream gets the same bytes),
//     that has not been used before, which fails for another tenant's key or another tenant header;
//   - the token's claims carry the marker (checked after the signature, in studioauth).
//
// Everything else about the call is judged as for any user token: signature, expiry, the Studio role.
//
// The same admission carries the token the control plane mints for an elevated call made for a person with
// no linked project user (role service_role, no project user): studioauth.relayedElevatedAccess admits it
// as an administrator, and only in the elevated acting mode.

// markRelayed returns r with the relayed admission recorded when r is a proven relayed call.
func (g tokenGuard) markRelayed(r *http.Request) *http.Request {
	bearer := bearerToken(r)
	if bearer == "" || !relayableRoute(r) {
		return r
	}
	if !mcpproof.VerifyRequest(g.replay, g.mcpKey, r, r.Header.Get(modes.TenantHeader), bearer, g.now()) {
		return r
	}
	return r.WithContext(mcpproof.WithRelayed(r.Context(), bearer))
}

// relayableRoute reports whether r is an MCP route whose path is in normal form.
func relayableRoute(r *http.Request) bool {
	p := r.URL.Path
	return r.URL.RawPath == "" && !strings.ContainsAny(p, "%\\") && path.Clean(p) == p && isMCPRoute(r.Method, p)
}
