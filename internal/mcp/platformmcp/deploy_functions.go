package platformmcp

// functionTools are the function tools: reading a deployed function and its kept versions, deploying functions and putting a kept version back. Their refusals are the plans' and the admission's, so they add no advice of their own.
func functionTools() []deployTool {
	return []deployTool{
		newDeployTool("get_function_source", "Get function source",
			"Get a deployed function's files: the live version, previous (the kept version just below it), or any kept version by number (the last 10 are kept; list_function_versions lists them).",
			deployHints(true, false), functionSourceRequest),
		newDeployTool("list_function_versions", "List function versions",
			"List the kept versions of a deployed function in one environment, newest first (the last 10): each version's number, when it was deployed, how (CLI or MCP), by which client, and the version it was copied from when it was a rollback. Also says which version is live.",
			deployHints(true, false), functionVersionsRequest),
		newDeployTool("deploy_functions", "Deploy functions",
			"Deploy functions to one environment: each with its entry module and other files, or a plan id to deploy once a person approved it. This replaces the code that is live. Preview and staging deploy at once; production answers approval_required until a person approves it in Studio. Which functions may use the service role key is never taken from here."+deployRules,
			deployHints(false, true), deployFunctionsRequest),
		newDeployTool("rollback_functions", "Roll back a function",
			"Put a kept version of one function back in one environment: name the function and the version list_function_versions returned, or a plan id to apply once a person approved it. This replaces the code that is live with that version's files, as a new version. Preview and staging roll back at once; production answers approval_required until a person approves it in Studio. It refuses when the function was deployed since the plan was made."+deployRules,
			deployHints(false, true), rollbackFunctionsRequest),
	}
}
