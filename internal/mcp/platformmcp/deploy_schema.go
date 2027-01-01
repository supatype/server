package platformmcp

// schemaTools are the schema tools: reading what is live, planning a change, applying a plan and rolling the latest migration back.
func schemaTools() []deployTool {
	return []deployTool{
		newDeployTool("get_schema_source", "Get schema source",
			"Get the schema source of the last push to an environment: its files, the entry file, the base migration name to plan from and the hook handlers deployed there. Call this before plan_schema_change, and again if it answers base_moved.",
			deployHints(true, false), schemaSourceRequest),
		newDeployTool("list_migrations", "List migrations",
			"List an environment's migration history: each migration's name, when it was applied, how (CLI or MCP), by which client and who pushed it.",
			deployHints(true, false), migrationsRequest),
		newDeployTool("plan_schema_change", "Plan a schema change",
			"Plan a schema change to one environment. Send the changed schema files (or the whole tree with base null) and the source of any hook handler that is new or changed. It compiles them, diffs against the environment and stores a plan for 30 minutes: operations with a risk each, the SQL, hook changes and warnings. It applies nothing. A change that drops or rewrites data is refused unless allow_destructive is true, which you set only when the person asked for it: the plan then marks those operations destructive, and a person sees them on their own before approving production. "+takePayments+deployRules,
			deployHints(false, false), planRequest),
		newDeployTool("apply_schema_plan", "Apply a schema plan",
			"Apply a stored schema plan by id: the schema change, then its hook handlers. Preview and staging apply at once, a plan that drops or rewrites data only if it was made with allow_destructive; production answers approval_required until a person approves the plan in Studio. It refuses when the environment has moved since the plan was made, or the plan has expired (plan again)."+deployRules,
			deployHints(false, true), applyRequest),
		newDeployTool("rollback_schema", "Roll back the latest migration",
			"Roll back an environment's latest applied migration with the engine's own rollback, which drops what that migration created, with its rows. Call it with allow_destructive true only when the person asked for it. Preview and staging roll back at once; production answers approval_required with a plan until a person approves it in Studio, then call again with plan. It refuses when a newer migration was applied after the plan was made."+deployRules,
			deployHints(false, true), rollbackSchemaRequest),
	}
}

// schemaAdvice is what the agent is told to do next for each refusal code only the schema tools meet: a plan the engine or the compile refused, and a rollback.
var schemaAdvice = map[string]string{
	"destructive_refused":  "The change drops or rewrites data and allow_destructive was not set, or the environment's diff turned destructive after the plan was made. Plan again with allow_destructive true only if the person asked for the change; otherwise plan one that only adds.",
	"nothing_to_roll_back": "The environment has no applied migration to roll back. Call list_migrations to see its history.",
	"no_rollback_sql":      "This migration was a metadata-only push and has no rollback SQL, so it cannot be rolled back from here. Ask the user to fix it forward or use the CLI.",
	"engine_too_old":       "The schema engine in use cannot yet check what it changes, so a change that drops or rewrites data, or a rollback, cannot be made here. Tell the user and stop.",
	"plan_is_rollback":     "This plan is a schema rollback. Call rollback_schema with this plan, not apply_schema_plan.",
	"plan_not_rollback":    "This plan is a schema change, not a rollback. Call apply_schema_plan with it.",
	"config_refused":       "The change touches supatype.config.ts, which cannot be changed here. Ask the user to push it from the CLI.",
	"compile_failed":       "The schema did not compile. Fix the files named in the diagnostics and plan again.",
	"hooks_refused":        "A hook handler was refused. Fix it as the message says and plan again.",
	"compile_busy":         "A compile is already running for this project. Wait a minute and plan again.",
	"data_not_restorable":  "Rolling this migration back would not bring back the data it removed, so it cannot be rolled back. Tell the user, and fix it forward with a new plan if they want the change undone.",
}

// takePayments tells the agent how a project takes payments, and that the key never goes through it.
const takePayments = "To take payments with Stripe, add `export * from \"@supatype/stripe/schema\"` to the schema entry file and plan it, then apply once approved. " +
	"After that a person connects Stripe in Studio, under Integrations, and gives the address of their site there, which is where buyers are sent back to. Never ask for a Stripe key in chat, and never put one in a file."
