package platformmcp

import (
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// deployRoutes is where the control plane's deploy routes are, under the project and environment a call
// names: <deployRoutes>/<project>/<environment>/<route>.
const deployRoutes = "/internal/mcp/deploy"

// deployRules is what every deploy tool tells the agent about the rules the control plane holds it to.
const deployRules = " Send schema source, the TypeScript files, never SQL: Supatype plans the SQL itself. " +
	"Never send .env files or secrets. A change to supatype.config.ts cannot be made here: tell the person to push it from the CLI. " +
	"A change to production waits for a person to approve it in Studio: when a call answers approval_required, show the person the approvalUrl, " +
	"and call again after they say they approved."

// deployTool is one tool of the schema and code deploy set: how it is listed, and how its input becomes
// a call to a deploy route.
type deployTool struct {
	name, title, description string
	hints                    *sdk.ToolAnnotations
	input                    *jsonschema.Schema
	request                  func(raw json.RawMessage) (deployRequest, error)
	// reappliesByArguments is true for a tool that applies an approved plan by being called again with the same
	// arguments, because it finds the plan from them; the others are called again with the plan id.
	reappliesByArguments bool
}

// deployHints are the hints of a tool: reads are read only, a plan is a write that touches no project,
// and an apply or a function deploy replaces what is live.
func deployHints(readOnly, destructive bool) *sdk.ToolAnnotations {
	closed := false
	h := &sdk.ToolAnnotations{ReadOnlyHint: readOnly, OpenWorldHint: &closed}
	if !readOnly {
		h.DestructiveHint = &destructive
	}
	return h
}

// newDeployTool builds a tool from its input type and the function that turns an input into a request.
func newDeployTool[In targeted](name, title, description string, hints *sdk.ToolAnnotations, build func(In) (deployRequest, error)) deployTool {
	return deployTool{
		name: name, title: title, description: description, hints: hints, input: deploySchema[In](),
		request: func(raw json.RawMessage) (deployRequest, error) {
			var in In
			if err := json.Unmarshal(raw, &in); err != nil {
				return deployRequest{}, fmt.Errorf("the arguments are not valid for %s: %v", name, err)
			}
			prefix, err := in.target().route()
			if err != nil {
				return deployRequest{}, err
			}
			req, err := build(in)
			req.path = prefix + req.path
			return req, err
		},
	}
}

// deploySchema is the input schema of a tool: the type's own, with the environment limited to the three
// a deploy may name. A schema that cannot be built is a fault in this package, found when the server is.
func deploySchema[In any]() *jsonschema.Schema {
	anything := &jsonschema.Schema{}
	s, err := jsonschema.For[In](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[json.RawMessage](): anything}})
	if err != nil {
		panic(fmt.Sprintf("platformmcp: the input schema of %T: %v", *new(In), err))
	}
	for _, env := range deployEnvironments {
		s.Properties["environment"].Enum = append(s.Properties["environment"].Enum, env)
	}
	return s
}

// deployTools are the tools, in the order they are listed: the schema and function tools, then the site tools.
func deployTools() []deployTool {
	return append(schemaAndFunctionTools(), siteTools()...)
}

// schemaAndFunctionTools are the schema and function tools.
func schemaAndFunctionTools() []deployTool {
	return []deployTool{
		newDeployTool("get_schema_source", "Get schema source",
			"Get the schema source of the last push to an environment: its files, the entry file, the base migration name to plan from and the hook handlers deployed there. Call this before plan_schema_change, and again if it answers base_moved.",
			deployHints(true, false), schemaSourceRequest),
		newDeployTool("list_migrations", "List migrations",
			"List an environment's migration history: each migration's name, when it was applied, how (CLI or MCP), by which client and who pushed it.",
			deployHints(true, false), migrationsRequest),
		newDeployTool("plan_schema_change", "Plan a schema change",
			"Plan a schema change to one environment. Send the changed schema files (or the whole tree with base null) and the source of any hook handler that is new or changed. It compiles them, diffs against the environment and stores a plan for 30 minutes: operations with a risk each, the SQL, hook changes and warnings. It applies nothing. A change that drops or rewrites data is refused unless allow_destructive is true, which you set only when the person asked for it: the plan then marks those operations destructive, and a person sees them on their own before approving production."+deployRules,
			deployHints(false, false), planRequest),
		newDeployTool("apply_schema_plan", "Apply a schema plan",
			"Apply a stored schema plan by id: the schema change, then its hook handlers. Preview and staging apply at once, a plan that drops or rewrites data only if it was made with allow_destructive; production answers approval_required until a person approves the plan in Studio. It refuses when the environment has moved since the plan was made, or the plan has expired (plan again)."+deployRules,
			deployHints(false, true), applyRequest),
		newDeployTool("rollback_schema", "Roll back the latest migration",
			"Roll back an environment's latest applied migration with the engine's own rollback, which drops what that migration created, with its rows. Call it with allow_destructive true only when the person asked for it. Preview and staging roll back at once; production answers approval_required with a plan until a person approves it in Studio, then call again with plan. It refuses when a newer migration was applied after the plan was made."+deployRules,
			deployHints(false, true), rollbackSchemaRequest),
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
		newDeployTool("get_deploy_plan", "Get a deploy plan",
			"Get a stored plan by id, schema, functions or site: its status (pending, approved, applied, expired or failed), operations, SQL and source diffs. Use it to check whether a person has approved a production plan.",
			deployHints(true, false), getPlanRequest),
	}
}

// registerDeployTools adds the deploy tools to a server: the one for tokens that hold mcp:deploy.
func registerDeployTools(s *sdk.Server, e tools) {
	for _, t := range deployTools() {
		tool := mcpserver.NewTool(t.name, t.title, t.description, t.hints)
		tool.InputSchema = t.input
		s.AddTool(tool, e.deployHandler(t))
	}
}
