package studioauth

import (
	"net/http"
	"strings"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
)

// msgRelayedMode is the refusal for a relayed token whose acting mode is not the one the call asks for.
const msgRelayedMode = "A relayed token is accepted only in the acting mode it was made for"

// msgRelayedRole is the refusal for an elevated relay token whose project role may not elevate.
const msgRelayedRole = "The project role this relayed call carries cannot act with elevated access"

// relayMarked reports whether the verified claims carry the relay marker.
func relayMarked(claims jwt.MapClaims) bool {
	marked, _ := claims[mcpproof.RelayClaim].(bool)
	return marked
}

// askedMode is the acting mode the request's header names, lowercased and trimmed, empty when it names none.
func askedMode(req *http.Request) string {
	return strings.ToLower(strings.TrimSpace(req.Header.Get(ActingModeHeader)))
}

// relayModeRefusal binds a relayed token to its mode: a token that carries the relay marker is judged only
// when the gateway admitted that exact bearer as a proven relayed call, and its mcp_mode claim is "studio"
// or "elevated" and equals the mode the call's header asks for. It covers both the linked user's relayed
// token and the elevated token made for a person with no linked user, so a token made for one mode cannot be
// replayed in another by changing a header. It returns nil for a token that is not marked.
func relayModeRefusal(req *http.Request, res Result) *Result {
	if res.Claims == nil || !relayMarked(res.Claims) {
		return nil
	}
	mode, _ := res.Claims[mcpproof.ModeClaim].(string)
	known := mode == ModeStudio || mode == ModeElevated
	if !relayedCall(req, res.Claims) || !known || mode != askedMode(req) {
		return &Result{Allowed: false, Message: msgRelayedMode, Sub: res.Sub}
	}
	return nil
}

// relayedElevatedAccess admits the token the control plane mints for an elevated call made for a person with
// no linked project user (Phase-15.7 MCP without a link). Its role claim is mcpproof.ElevatedRelayRole, which
// no upstream knows, and it names no project user, so there is no studio_members row to look a role up from:
// the control plane carries the project role it resolved in the mcp_role claim.
//
// It is admitted only when every one of these holds:
//
//   - the gateway admitted the exact bearer as a proven relayed call: the route is an MCP route, a v2 proof
//     verified under this tenant's key for this method, target and body and was not used before
//     (gateway/relayed_mcp.go), and the token carries the relay marker (relayedCall);
//   - the signature, expiry and user audience were checked (identityRefusal ran first) and the token's mode
//     is elevated and equals the call's header (relayModeRefusal ran first);
//   - the role claim names a project role this deployment knows whose capability set holds ElevatedSQL.
//
// The caller then acts with that role's permissions, as a linked member of that role would, and the role is
// the one recorded as the actor's role in the audit. Elevated mode never forwards this token: the proxy
// replaces it with the project's service role key (setServiceRole). It returns false for any other token.
func relayedElevatedAccess(req *http.Request, res Result) (Result, bool) {
	if res.Claims == nil || strings.TrimSpace(res.Sub) == "" || !isRelayedElevated(req, res) {
		return Result{}, false
	}
	role, _ := res.Claims[mcpproof.RoleClaim].(string)
	perms, known := PermissionsForRole(role)
	if !known || !perms.ElevatedSQL {
		return Result{Allowed: false, Message: msgRelayedRole, Sub: res.Sub}, true
	}
	return Result{Allowed: true, Message: "ok", Role: role, Sub: res.Sub, Permissions: &perms, Claims: res.Claims}, true
}

// isRelayedElevated reports whether res is a verified, proven relayed token made for an elevated call with no linked user.
func isRelayedElevated(req *http.Request, res Result) bool {
	role, _ := res.Claims["role"].(string)
	mode, _ := res.Claims[mcpproof.ModeClaim].(string)
	return role == mcpproof.ElevatedRelayRole && mode == ModeElevated && relayedCall(req, res.Claims)
}
