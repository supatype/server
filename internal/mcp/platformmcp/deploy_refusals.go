package platformmcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// deployAdvice is what the agent is told to do next for each refusal code the deploy routes make (Phase
// 15.8 contract). The control plane's own message leads; this follows it, or stands alone when there is none.
var deployAdvice = map[string]string{
	"deploy_not_granted":    "This connection was not given permission to change schema or code. Ask the user to reconnect and choose the level that allows it.",
	"no_deploy_role":        "The user's role in this project does not allow this. Ask a project admin to give them access.",
	"destructive_refused":   "The change drops or rewrites data and allow_destructive was not set, or the environment's diff turned destructive after the plan was made. Plan again with allow_destructive true only if the person asked for the change; otherwise plan one that only adds.",
	"nothing_to_roll_back":  "The environment has no applied migration to roll back. Call list_migrations to see its history.",
	"no_rollback_sql":       "This migration was a metadata-only push and has no rollback SQL, so it cannot be rolled back from here. Ask the user to fix it forward or use the CLI.",
	"engine_too_old":        "The schema engine in use cannot yet check what it changes, so a change that drops or rewrites data, or a rollback, cannot be made here. Tell the user and stop.",
	"plan_is_rollback":      "This plan is a schema rollback. Call rollback_schema with this plan, not apply_schema_plan.",
	"plan_not_rollback":     "This plan is a schema change, not a rollback. Call apply_schema_plan with it.",
	"config_refused":        "The change touches supatype.config.ts, which cannot be changed here. Ask the user to push it from the CLI.",
	"compile_failed":        "The schema did not compile. Fix the files named in the diagnostics and plan again.",
	"hooks_refused":         "A hook handler was refused. Fix it as the message says and plan again.",
	"base_moved":            "The environment has changed since this plan was made. Read what is live again (get_schema_source for the schema, get_function_source for functions, a new stage_site_files for the site), rebuild the change on it and plan again.",
	"plan_applied":          "This plan was applied already. Call get_deploy_plan to see it.",
	"plan_expired":          "This plan has expired. Plan again.",
	"too_large":             "The call was too large. Send fewer files in one call.",
	"compile_busy":          "A compile is already running for this project. Wait a minute and plan again.",
	"rate_limited":          "Too many plans or applies in the last hour. Wait before trying again, and tell the user.",
	"audit_unavailable":     "The change could not be recorded, so it was not made. Try again shortly.",
	"validation_error":      "A file, path or argument was refused as sent. Correct it as the message says and call again.",
	"draft_expired":         "This draft has expired. Stage the files again to open a new draft.",
	"draft_changed":         "The draft changed after the plan was made. Call publish_site again to make a new plan, and ask for approval again if it is production.",
	"not_a_draft":           "That id is not an open draft. It may be published already: stage the files again for a new draft.",
	"not_publishable":       "That deployment cannot be used as it is now. Stage the files again and publish the new draft.",
	"blobs_missing":         "Some stored files are gone. Stage the draft's files again.",
	"precompressed_refused": "A file ending .br or .gz cannot be sent here: it would be served in place of the file without that ending. Send the plain file; the site is compressed for the visitor.",
	"precompressed_sibling": "A file you changed has a .br or .gz file beside it that visitors would be sent instead. Call stage_site_files with the draft id and remove listing those files, then call publish_site again.",
	"invalid_path":          "A file path was refused: use relative paths under the site root, with no .. segments and no .env files.",
	"site_file_too_large":   "A file is over 3 MiB. Ask the user to deploy this site from the CLI.",
	"site_too_large":        "The site is over 20 MiB or the tier's limit. Ask the user to deploy it from the CLI.",
	"site_too_many_files":   "The site has more than 2,000 files or the tier's limit. Ask the user to deploy it from the CLI.",
	"already_live":          "That deployment is already the live site.",
	"not_finalized":         "That deployment never went live, so it cannot be rolled back to.",
	"no_previous":           "There is no earlier site of this environment to go back to.",
	"not_found":             "Nothing with that project, environment, plan, draft or deployment was found. Check the project (list_projects), the environment and the id.",
	"data_not_restorable":   "Rolling this migration back would not bring back the data it removed, so it cannot be rolled back. Tell the user, and fix it forward with a new plan if they want the change undone.",
	"pointer_not_pushed":    "The new site is recorded but is not serving yet. Call again with the same arguments to retry.",
	"retry":                 "A stored file was cleaned up while the call ran. Send the same call again.",
	"too_many_drafts":       "This environment already has 3 open drafts. Publish one of them, or call stage_site_files with a draft id to add to one; an unpublished draft expires an hour after its last call.",
}

// deployRefusalBody is a deploy route's refusal: a code, a message, and for a failed compile where.
type deployRefusalBody struct {
	Error       string       `json:"error"`
	Message     string       `json:"message"`
	Diagnostics []diagnostic `json:"diagnostics"`
}

type diagnostic struct {
	File    string `json:"file"`
	Line    *int   `json:"line"`
	Message string `json:"message"`
}

// deployRefusal is the error for a refused deploy call. A code the contract names reaches the agent with
// its message, and what to do next; a refusal every route shares (a bad proof, a project outside the
// grant) is told as the other platform tools tell it. Any other code, such as one the schema engine
// raised, reaches the agent as itself with its message.
func deployRefusal(a answer) error {
	var b deployRefusalBody
	_ = json.Unmarshal(a.body, &b)
	advice, known := deployAdvice[b.Error]
	if !known && isSharedRefusal(a.status, b.Error) {
		return refusalFor(a)
	}
	if !known {
		advice = unlistedAdvice
	}
	parts := []string{b.Error + ":"}
	if b.Message != "" {
		parts = append(parts, b.Message)
	}
	for _, d := range b.Diagnostics {
		parts = append(parts, diagnosticText(d))
	}
	parts = append(parts, advice)
	return refusal{denied: a.status < http.StatusInternalServerError, message: strings.Join(parts, " ")}
}

// unlistedAdvice follows a refusal code the deploy contract does not list.
const unlistedAdvice = "Tell the user what the message says. Do not send the same call again unchanged."

// isSharedRefusal says whether a refusal is one the account checks every platform tool passes through make,
// which refusalFor tells as the other tools tell it.
func isSharedRefusal(status int, code string) bool {
	if _, data := dataRefusals[code]; data {
		return true
	}
	switch code {
	case "", "invalid_proof", "not_granted", "ambiguous_project":
		return true
	}
	return status == http.StatusUnauthorized
}

func diagnosticText(d diagnostic) string {
	if d.Line == nil {
		return fmt.Sprintf("[%s: %s]", d.File, d.Message)
	}
	return fmt.Sprintf("[%s line %d: %s]", d.File, *d.Line, d.Message)
}
