package platformmcp

// planTools are the tools that read a stored plan of any kind.
func planTools() []deployTool {
	return []deployTool{
		newDeployTool("get_deploy_plan", "Get a deploy plan",
			"Get a stored plan by id, schema, functions, site or cors_origins: its status (pending, approved, applied, expired or failed), operations, SQL and source diffs. Use it to check whether a person has approved a production plan.",
			deployHints(true, false), getPlanRequest),
		newDeployTool("list_deploy_plans", "List recent deploy plans",
			"List the environment's recent deploy plans, newest first, as summaries: id, kind (schema, functions, site or cors_origins), status, who made it and when, whether a person must approve it, and when it expires. Use it to find a plan whose plan call timed out, then call get_deploy_plan with its id. Optionally narrow by kind and set limit (default 10, at most 50).",
			deployHints(true, false), listPlansRequest),
	}
}

// planAdvice is what the agent is told to do next for each refusal code every plan has, whichever kind it is: it moved, was applied, expired, or is not there.
var planAdvice = map[string]string{
	"base_moved":   "The environment has changed since this plan was made. Read what is live again (get_schema_source for the schema, get_function_source for functions, a new stage_site_files for the site), rebuild the change on it and plan again.",
	"plan_applied": "This plan was applied already. Call get_deploy_plan to see it.",
	"plan_expired": "This plan has expired. Plan again.",
	"not_found":    "Nothing with that project, environment, plan, draft or deployment was found. Check the project (list_projects), the environment and the id.",
}
