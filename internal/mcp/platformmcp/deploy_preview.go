package platformmcp

import "net/http"

// previewCost is what create_preview_environment tells the agent about cost, as the control plane's answer
// does every time (PREVIEW_COST in the control plane's internal-mcp-deploy-preview.ts). Previews are billed by
// the hour. The text is the control plane's one cost notice (previewCostNotice in supatype-cloud's plan-copy.ts),
// word for word; testdata/preview_cost_notice.txt holds its copy and a test holds this constant to it.
const previewCost = "A preview environment costs 0.01344 an hour for every hour it exists, awake or asleep, about 2.26 for its full 7 days. Preview hours are outside the spend cap, and the plan's compute credit does not cover them. Its database, file storage and egress count toward your plan's allowance like any other usage. It is deleted 7 days after it is created. "

// createPreviewInput names the project whose preview environment to create. It names no environment: the
// preview is the environment, and its schema is copied from production.
type createPreviewInput struct {
	Project    string `json:"project" jsonschema:"the project, as list_projects returns it: its ref or slug"`
	CopySchema *bool  `json:"copy_schema,omitempty" jsonschema:"true (the default) to copy production's schema and hook handlers into the preview once it is ready, so a plan can be tried on a real shape. No data is ever copied. false leaves the preview empty"`
}

// target is production, which the control plane's route names as the source of the schema copy.
func (in createPreviewInput) target() onEnvironment {
	return onEnvironment{Project: in.Project, Environment: "production"}
}

// createPreviewBody is what the route takes.
type createPreviewBody struct {
	CopySchema *bool `json:"copy_schema,omitempty"`
}

func createPreviewRequest(in createPreviewInput) (deployRequest, error) {
	return deployRequest{method: http.MethodPost, path: "/preview", body: createPreviewBody{CopySchema: in.CopySchema}}, nil
}

// previewTools are the tools that make the environment the others are tried on.
func previewTools() []deployTool {
	return []deployTool{
		newDeployTool("create_preview_environment", "Create the preview environment",
			previewCost+"Create the project's preview environment, where a schema change, functions or a site can be tried before production, and answer it if it exists already: calling again creates nothing. "+
				"Only an owner or admin of the project's organisation may; the project's plan must allow another environment. "+
				"Tell the person it was created, what it costs (as stated above) and when it expires. The call answers at once, with the preview and the copy as {state: pending}. The environment takes a few minutes to build, and with copy_schema (the default) production's schema and hook handlers are copied into it after it is built, as the last step of setting it up: call this tool again to see where the copy stands. "+
				"The copy answers one of six states: pending (still running), copied (with the migration it reached), copy_failed (with the reason, which is not a failure of the call: the preview exists, empty), not_requested (copy_schema was false), production_has_no_schema (production has nothing to copy) or preview_has_schema (the preview already has a schema). not_requested, production_has_no_schema and preview_has_schema are end states where nothing was copied and nothing will be: use the preview as it is. Use the environment preview in the other tools once the copy is copied or has ended in one of those. "+
				"Data is never copied, so a plan that passes on the preview can still fail on production's rows.",
			deployHints(false, false), createPreviewRequest),
	}
}

// previewAdvice is what the agent is told to do next for each refusal code only the preview route makes.
var previewAdvice = map[string]string{
	"environment_limit_reached": "The project's plan has no room for another environment. Tell the user; a plan with more environments per project allows a preview.",
	"project_not_ready":         "The project is not active yet, so it cannot have another environment. Wait for it to finish starting and call again.",
}
