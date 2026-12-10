package studioauth

import (
	"net/http"
	"strings"
)

// relayedServiceRole is the role claim of the token the control plane mints for an elevated call made
// for a person with no linked project user (Phase-15.7 MCP without a link). The token names no project
// user, so there is no studio_members row to look the role up from.
const relayedServiceRole = "service_role"

// msgRelayedServiceRoleMode is the refusal for such a token on any call that is not elevated.
const msgRelayedServiceRoleMode = "A relayed service role token is accepted only for an elevated call"

// relayedElevatedAccess admits a token whose role claim is service_role as an administrator, and only
// when every one of these holds:
//
//   - the gateway admitted the exact bearer as a proven relayed call: the route is an MCP route, the
//     proof verified under this tenant's key for this method, target and body, and was not used before
//     (gateway/relayed_mcp.go), and the token carries the relay marker (relayedCall);
//   - the signature, expiry and user audience have been checked (identityRefusal ran first);
//   - the call asks for the elevated acting mode, which the control plane sets only after it checked the
//     person's role holds elevatedSql.
//
// It returns false for any other token, which is then judged as before. A token that meets the first two
// but not the third is refused rather than looked up, so it cannot be used to act in another mode.
//
// Elevated mode never forwards this token: the proxy replaces it with the project's service role key
// (setServiceRole), so what it grants is exactly what an elevated Studio call already has. The subject is
// the platform account that made the call, which is recorded as the actor of every elevated write.
func relayedElevatedAccess(req *http.Request, res Result) (Result, bool) {
	if res.Claims == nil || strings.TrimSpace(res.Sub) == "" || !isRelayedServiceRole(req, res) {
		return Result{}, false
	}
	if mode := strings.ToLower(strings.TrimSpace(req.Header.Get(ActingModeHeader))); mode != ModeElevated {
		return Result{Allowed: false, Message: msgRelayedServiceRoleMode, Sub: res.Sub}, true
	}
	perms, _ := PermissionsForRole(RoleAdmin)
	return Result{Allowed: true, Message: "ok", Role: RoleAdmin, Sub: res.Sub, Permissions: &perms, Claims: res.Claims}, true
}

// isRelayedServiceRole reports whether res is a verified token claiming service_role on a proven relayed call.
func isRelayedServiceRole(req *http.Request, res Result) bool {
	role, _ := res.Claims["role"].(string)
	return role == relayedServiceRole && relayedCall(req, res.Claims)
}
