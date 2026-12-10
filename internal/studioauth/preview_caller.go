package studioauth

import "net/http"

// previewCaller decides who is calling a preview link route, for every operation on it.
//
// A signed-in member goes through ResolveAccess, as before. The Cloud control plane holds no
// member's token: it checks the member itself and calls the project's gateway as the project, with
// the service role key, naming the member's Studio role and id in the identity headers. That call
// is judged by the same rules as a member of that role. The draft visibility setting lives in the
// project's database, so the role decision stays here instead of being copied into the control
// plane; the service role key already reads every draft directly, so trusting its headers grants
// it nothing it does not have.
//
// The headers mean nothing without the key. A role that is missing or not one the shared matrix
// knows is refused, never treated as an owner.
func previewCaller(req *http.Request, c Config) Result {
	if !isServiceRole(req, c) {
		return ResolveAccess(req, c)
	}
	return serviceRoleCaller(req)
}

// serviceRoleCaller reads the acting member from the identity headers of a service role call.
//
// The id is required, so every relayed link names who handed it out. No authorization decision
// reads it (revoking one link asks nothing of who minted it); it fills created_by, which is shown
// in the list. It must be a user id, because that column is a uuid.
func serviceRoleCaller(req *http.Request) Result {
	role := req.Header.Get(StudioRoleHeader)
	actor := req.Header.Get(StudioActorHeader)

	perms, known := PermissionsForRole(role)
	if !known {
		return Result{
			Message: "A service role call must name a known Studio role in " + StudioRoleHeader,
			Role:    role,
		}
	}
	if !uuidText.MatchString(actor) {
		return Result{Message: StudioActorHeader + " must name the acting member's user id", Role: role}
	}
	return Result{Allowed: true, Message: "ok", Role: role, Sub: actor, Permissions: &perms}
}
