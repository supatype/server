package gateway

import (
	"encoding/json"
	"net/http"
	"path"
	"strings"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/studioctx"
	"github.com/supatype/server/internal/tokenaud"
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
// A project token that carries the marker and was not admitted this way is refused 401 on any route
// (refusesUnadmittedRelay), and the acting mode header must equal the token's mcp_mode claim
// (studioauth.relayModeRefusal), so the marker is poison everywhere except a proven MCP call.
//
// Everything else about the call is judged as for any user token: signature, expiry, the Studio role.
//
// The same admission carries the token the control plane mints for an elevated call made for a person with
// no linked project user (role supatype_mcp_elevated, which no upstream knows): studioauth.relayedElevatedAccess
// admits it with the project role its mcp_role claim names, only when that role may elevate, and only in
// the elevated acting mode.

// markRelayed returns r with the relayed admission recorded when r is a proven relayed call. proofBad is
// true when r was shaped like a relayed call and its proof did not verify.
func (g tokenGuard) markRelayed(r *http.Request) (out *http.Request, proofBad bool) {
	bearer := bearerToken(r)
	if bearer == "" || !relayableRoute(r) {
		return r, false
	}
	if !mcpproof.VerifyRequestV2(g.replay, g.mcpKey, r, r.Header.Get(modes.TenantHeader), bearer, g.now()) {
		return r, true
	}
	return r.WithContext(mcpproof.WithRelayed(r.Context(), bearer)), false
}

// refusesUnadmittedRelay reports whether r presents a token this project signed that carries the relay
// marker, though markRelayed did not admit that token for this request. The marker is meant to be worth
// something only on a proven MCP call, so it is refused everywhere else, before any route sees the token.
func (g tokenGuard) refusesUnadmittedRelay(r *http.Request) bool {
	for _, token := range studioctx.PresentedTokens(r) {
		if token != "" && !mcpproof.Relayed(r.Context(), token) && g.relayMarked(token) {
			return true
		}
	}
	return false
}

// relayMarked reports whether token is one this project signed that carries the relay marker.
func (g tokenGuard) relayMarked(token string) bool {
	if !tokenaud.SignedWith(token, g.secrets) {
		return false
	}
	// SignedWith has just parsed and verified this token, so reading its claims cannot fail here; on any
	// surprise the claims stay empty and the token reads as unmarked.
	claims := jwt.MapClaims{}
	_, _, _ = jwt.NewParser().ParseUnverified(token, claims)
	marked, _ := claims[mcpproof.RelayClaim].(bool)
	return marked
}

// refuseRelayMarker answers a call that carries a relay marker it was not admitted with.
func refuseRelayMarker(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    "relay_not_admitted",
		"message": "This token is made for a relayed MCP call and is not accepted here.",
	})
}

// relayableRoute reports whether r is an MCP route whose path is in normal form.
func relayableRoute(r *http.Request) bool {
	p := r.URL.Path
	return r.URL.RawPath == "" && !strings.ContainsAny(p, "%\\") && path.Clean(p) == p && isMCPRoute(r.Method, p)
}
