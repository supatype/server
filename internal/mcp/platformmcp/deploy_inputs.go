package platformmcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// deployEnvironments are the environments a deploy tool may name. There is no default: a change that
// goes to the wrong environment cannot be told apart from one that went to the right one.
var deployEnvironments = []string{"production", "staging", "preview"}

// onEnvironment is what every deploy tool names: the project and the environment of it the call is for.
type onEnvironment struct {
	Project     string `json:"project" jsonschema:"the project, as list_projects returns it: its ref or slug"`
	Environment string `json:"environment" jsonschema:"production, staging or preview. There is no default: name the environment this call is for"`
}

func (o onEnvironment) target() onEnvironment { return o }

// route is the control plane route prefix for the project and environment, once both are plain.
func (o onEnvironment) route() (string, error) {
	project, env := strings.TrimSpace(o.Project), strings.TrimSpace(o.Environment)
	if project == "" {
		return "", errors.New("project is required: pass the ref or slug that list_projects returned")
	}
	if !plainIdentifier.MatchString(project) {
		return "", fmt.Errorf("project %q is not valid: use the ref or slug exactly as list_projects returned it (letters, digits, dash and underscore only, up to 64 characters)", project)
	}
	if !slices.Contains(deployEnvironments, env) {
		return "", fmt.Errorf("environment is required and must be one of %s", strings.Join(deployEnvironments, ", "))
	}
	return deployRoutes + "/" + url.PathEscape(project) + "/" + url.PathEscape(env), nil
}

// sourceFile is one schema source file as an agent sends it.
type sourceFile struct {
	Path    string `json:"path" jsonschema:"the file's path under the project, posix style, as get_schema_source returned it"`
	Content string `json:"content" jsonschema:"the whole text of the file"`
}

// hookSource is a hook handler's code, as supatype push uploads it.
type hookSource struct {
	Name   string            `json:"name" jsonschema:"the hook handler's name"`
	Source string            `json:"source" jsonschema:"the handler's entry module"`
	Files  map[string]string `json:"files,omitempty" jsonschema:"for a handler of several files, every file by path (index.ts must be one)"`
}

// functionBundle is one function as deployed.
type functionBundle struct {
	Name       string            `json:"name" jsonschema:"the function's name"`
	Entrypoint string            `json:"entrypoint" jsonschema:"the path of the entry module"`
	Source     string            `json:"source" jsonschema:"the entry module's text"`
	Files      map[string]string `json:"files,omitempty" jsonschema:"every other module of the function, by posix path"`
}

type schemaSourceInput struct{ onEnvironment }

type migrationsInput struct{ onEnvironment }

// planBody is what plan_schema_change sends: the plan route's body.
type planBody struct {
	Base    *string         `json:"base" jsonschema:"the migration name get_schema_source returned as base, or null when files is the whole schema tree"`
	Files   []sourceFile    `json:"files" jsonschema:"the whole schema tree when base is null, otherwise only the files that changed"`
	Removed []string        `json:"removed,omitempty" jsonschema:"paths of schema files that were deleted"`
	Entry   string          `json:"entry,omitempty" jsonschema:"the schema entry file, when it is not the one get_schema_source returned"`
	Renames json.RawMessage `json:"renames,omitempty" jsonschema:"renames the change makes, so a rename is not planned as a drop and a create"`
	Hooks   []hookSource    `json:"hooks,omitempty" jsonschema:"the source of every hook handler that is new or changed"`
}

type planSchemaInput struct {
	onEnvironment
	planBody
}

// planRef names a stored plan by its id.
type planRef struct {
	Plan string `json:"plan" jsonschema:"the plan id that plan_schema_change or deploy_functions returned"`
}

// planInput is what the tools that name a stored plan take.
type planInput struct {
	onEnvironment
	planRef
}

type functionSourceInput struct {
	onEnvironment
	Name    string `json:"name" jsonschema:"the function's name"`
	Version string `json:"version,omitempty" jsonschema:"live (the default) or previous, the one bundle kept from before the last deploy"`
}

// deployFunctionsInput takes the functions to deploy, or the id of a plan that already holds them.
type deployFunctionsInput struct {
	onEnvironment
	Functions []functionBundle `json:"functions,omitempty" jsonschema:"the functions to deploy, each with its entry module and other files. Send this or plan, not both"`
	Plan      string           `json:"plan,omitempty" jsonschema:"the plan id a production deploy returned, to deploy it once a person has approved it. Send this or functions, not both"`
}
