package studioauth

import "net/http"

// SiteRebuildNeed is what a call on the content rebuild API needs.
type SiteRebuildNeed int

const (
	// RebuildRead lists and reads rebuilds: any role that may read content.
	RebuildRead SiteRebuildNeed = iota
	// RebuildNow presses "Rebuild now": a role that may deploy or write, since editors write the
	// content they want to see live. The hourly limit and the one-in-flight rule bound the cost.
	RebuildNow
	// RebuildDeploy tests the target and resumes a paused trigger, which stay with deploy as
	// setting up a target does.
	RebuildDeploy
	// RebuildServiceOnly reports a deployment live. Only the project's own control plane does it.
	RebuildServiceOnly
)

// SiteRebuildCLI is who a caller is when the project's service role key admitted them and named no
// member: the CLI, or the control plane acting for itself.
const SiteRebuildCLI = "cli"

// SiteRebuildAccess admits a caller to the content rebuild API and says who they are: the Studio
// user's id, or SiteRebuildCLI for the service role key. The service role key is admitted for every
// need; the Cloud control plane checks the member's role itself and then calls as the project.
func SiteRebuildAccess(c Config) func(w http.ResponseWriter, req *http.Request, need SiteRebuildNeed) (string, bool) {
	return func(w http.ResponseWriter, req *http.Request, need SiteRebuildNeed) (string, bool) {
		if isServiceRole(req, c) {
			return serviceRoleActor(req), true
		}
		if need == RebuildServiceOnly {
			refuseNotService(w, req)
			return "", false
		}
		result := ResolveAccess(req, c)
		if !result.Allowed {
			writeRefusal(w, result)
			return "", false
		}
		if !rebuildPermitted(permissionsOf(result), need) {
			WriteErrorBody(w, http.StatusForbidden, "Studio role \""+result.Role+"\" cannot do this to content rebuilds")
			return "", false
		}
		return result.Sub, true
	}
}

// serviceRoleActor is who a service role call acts for: the member the Cloud control plane names in the
// identity headers, read as the preview routes read them, or SiteRebuildCLI when there is none. It
// decides only who is recorded; the key admits the call either way, and the headers mean nothing
// without it.
func serviceRoleActor(req *http.Request) string {
	if relayed := serviceRoleCaller(req); relayed.Allowed {
		return relayed.Sub
	}
	return SiteRebuildCLI
}

// rebuildPermitted is whether a role's permissions cover a need.
func rebuildPermitted(perms StudioPermissions, need SiteRebuildNeed) bool {
	switch need {
	case RebuildRead:
		return perms.Read
	case RebuildNow:
		return perms.Deploy || perms.Write
	case RebuildDeploy:
		return perms.Deploy
	}
	return false
}

// refuseNotService answers a call to a service-only route that did not carry the key: 401 when it
// carried no credential at all, 403 when it carried one that is not the key.
func refuseNotService(w http.ResponseWriter, req *http.Request) {
	if extractBearerToken(req) == "" {
		WriteErrorBody(w, http.StatusUnauthorized, msgAuthRequired)
		return
	}
	WriteErrorBody(w, http.StatusForbidden, "only the project's service role key may report a deployment")
}
