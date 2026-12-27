package platformmcp

import (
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

// renameJournal is the parsed supatype/renames.json a schema change carries: declared renames, so a
// rename is planned as a rename rather than a drop and a create. Its shape is the rename journal the
// schema extractor reads (packages/schema-extract/src/rename-journal.ts).
type renameJournal struct {
	Version int                  `json:"version" jsonschema:"the rename journal format version: 1"`
	Renames []renameJournalEntry `json:"renames" jsonschema:"the declared renames the change makes"`
}

// renameJournalEntry is one declared rename in the rename journal.
type renameJournalEntry struct {
	ID         string `json:"id" jsonschema:"the entry's id"`
	Kind       string `json:"kind" jsonschema:"column or table"`
	Table      string `json:"table" jsonschema:"the table, for a column rename, or the old table name for a table rename"`
	From       string `json:"from" jsonschema:"the old column or table name"`
	To         string `json:"to" jsonschema:"the new column or table name"`
	DeclaredBy string `json:"declared_by" jsonschema:"who declared the rename"`
	DeclaredAt string `json:"declared_at" jsonschema:"when the rename was declared, as an ISO 8601 timestamp"`
}

// planBody is what plan_schema_change sends: the plan route's body.
type planBody struct {
	Base    *string        `json:"base" jsonschema:"the migration name get_schema_source returned as base, or null when files is the whole schema tree"`
	Files   []sourceFile   `json:"files" jsonschema:"the whole schema tree when base is null, otherwise only the files that changed"`
	Removed []string       `json:"removed,omitempty" jsonschema:"paths of schema files that were deleted"`
	Entry   string         `json:"entry,omitempty" jsonschema:"the schema entry file, when it is not the one get_schema_source returned"`
	Renames *renameJournal `json:"renames,omitempty" jsonschema:"the parsed supatype/renames.json rename journal, so a rename is not planned as a drop and a create"`
	Hooks   []hookSource   `json:"hooks,omitempty" jsonschema:"the source of every hook handler that is new or changed"`

	AllowDestructive bool `json:"allow_destructive,omitempty" jsonschema:"true only when the person asked for a change that drops or rewrites data (a removed table or column, a column rewrite). Without it such a change is refused. With it the plan marks those operations destructive: preview and staging then apply it when you call apply_schema_plan, and production still waits for a person to approve it in Studio, who sees them on their own"`
}

type planSchemaInput struct {
	onEnvironment
	planBody
}

// planRef names a stored plan by its id.
type planRef struct {
	Plan string `json:"plan" jsonschema:"the plan id that plan_schema_change, deploy_functions or rollback_functions returned"`
}

// planInput is what the tools that name a stored plan take.
type planInput struct {
	onEnvironment
	planRef
}

// listPlansInput narrows the plans list_deploy_plans returns.
type listPlansInput struct {
	onEnvironment
	Kind  string `json:"kind,omitempty" jsonschema:"only plans of this kind: schema, functions, site or cors_origins. Omit for every kind"`
	Limit int    `json:"limit,omitempty" jsonschema:"how many plans to return, newest first: 1 to 50. Omit for 10"`
}

// rollbackSchemaInput takes the choice to plan a rollback, or the id of a rollback plan to apply.
type rollbackSchemaInput struct {
	onEnvironment
	AllowDestructive bool   `json:"allow_destructive,omitempty" jsonschema:"true only when the person asked to roll back the environment's latest migration, which drops what it created. Send this or plan, not both"`
	Plan             string `json:"plan,omitempty" jsonschema:"the plan id a production rollback returned, to roll back once a person has approved it. Send this or allow_destructive, not both"`
}

type functionSourceInput struct {
	onEnvironment
	Name    string `json:"name" jsonschema:"the function's name"`
	Version string `json:"version,omitempty" jsonschema:"live (the default), previous (the kept version just below the live one), or a kept version number as list_function_versions returns it"`
}

// functionVersionsInput names the function whose kept versions list_function_versions returns.
type functionVersionsInput struct {
	onEnvironment
	Name string `json:"name" jsonschema:"the function's name"`
}

// rollbackFunctionsInput names a kept version of one function to put back, or the plan a production
// rollback returned, to apply once a person approved it.
type rollbackFunctionsInput struct {
	onEnvironment
	Name    string `json:"name,omitempty" jsonschema:"the function's name. Send name and version, or plan, not both"`
	Version int    `json:"version,omitempty" jsonschema:"the kept version to put back, a number list_function_versions returned (the last 10 are kept)"`
	Plan    string `json:"plan,omitempty" jsonschema:"the plan id a production rollback returned, to apply it once a person has approved it. Send this or name and version, not both"`
}

// deployFunctionsInput takes the functions to deploy, or the id of a plan that already holds them.
type deployFunctionsInput struct {
	onEnvironment
	Functions []functionBundle `json:"functions,omitempty" jsonschema:"the functions to deploy, each with its entry module and other files. Send this or plan, not both"`
	Plan      string           `json:"plan,omitempty" jsonschema:"the plan id a production deploy returned, to deploy it once a person has approved it. Send this or functions, not both"`
}
