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
	destructiveWrite := destructive && !readOnly
	return &sdk.ToolAnnotations{
		ReadOnlyHint:    readOnly,
		DestructiveHint: &destructiveWrite,
		OpenWorldHint:   &closed,
	}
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
			if req.before != nil {
				req.before.path = prefix + req.before.path
			}
			return req, err
		},
	}
}

// deploySchema is the input schema of a tool: the type's own, with the environment limited to the three
// a deploy may name. A schema that cannot be built is a fault in this package, found when the server is.
func deploySchema[In any]() *jsonschema.Schema {
	// A json.RawMessage input (update_project_setting's value) is any JSON scalar, array or object,
	// but the property must still name its types: MCP directories reject a parameter with no type.
	rawValue := &jsonschema.Schema{Types: []string{"boolean", "string", "number", "array", "object"}}
	s, err := jsonschema.For[In](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[json.RawMessage](): rawValue}})
	if err != nil {
		panic(fmt.Sprintf("platformmcp: the input schema of %T: %v", *new(In), err))
	}
	if prop, ok := s.Properties["environment"]; ok {
		for _, env := range deployEnvironments {
			prop.Enum = append(prop.Enum, env)
		}
	}
	return s
}

// registerDeployTools adds the deploy tools to a server: the one for tokens that hold mcp:deploy.
func registerDeployTools(s *sdk.Server, e tools) {
	for _, t := range deployTools(e.groups) {
		tool := mcpserver.NewTool(t.name, t.title, t.description, t.hints)
		tool.InputSchema = t.input
		s.AddTool(tool, e.deployHandler(t))
	}
}
