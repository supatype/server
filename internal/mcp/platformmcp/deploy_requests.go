package platformmcp

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// deployRequest is one call to a deploy route: the path under the project and environment, and a body
// for the methods that carry one.
type deployRequest struct {
	method string
	path   string
	query  url.Values
	body   any
	// maxBody is the most the encoded body may be, when a tool may send more than maxDeployRequest. Zero is the default.
	maxBody int
	// long is a call that builds a plan, which compiles the source and may take most of a minute.
	long bool
	// before is a call that must succeed before this one, such as an owner unlock of a setting.
	before *deployRequest
}

// targeted is an input that names a project and environment.
type targeted interface{ target() onEnvironment }

func schemaSourceRequest(schemaSourceInput) (deployRequest, error) {
	return deployRequest{method: http.MethodGet, path: "/schema/source"}, nil
}

func migrationsRequest(migrationsInput) (deployRequest, error) {
	return deployRequest{method: http.MethodGet, path: "/schema/migrations"}, nil
}

func planRequest(in planSchemaInput) (deployRequest, error) {
	if len(in.Files) == 0 && len(in.Removed) == 0 {
		return deployRequest{}, errors.New("files is required: send the whole schema tree with base null, or the files that changed")
	}
	return deployRequest{method: http.MethodPost, path: "/schema/plan", body: in.planBody, long: true}, nil
}

func applyRequest(in planInput) (deployRequest, error) {
	if err := planIDOf(in.Plan); err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodPost, path: "/schema/apply", body: in.planRef}, nil
}

// schemaRollbackBody is what rollback_schema sends: the choice to plan one, or the plan to apply, never both.
type schemaRollbackBody struct {
	AllowDestructive bool   `json:"allow_destructive,omitempty"`
	Plan             string `json:"plan,omitempty"`
}

func rollbackSchemaRequest(in rollbackSchemaInput) (deployRequest, error) {
	if in.AllowDestructive == (in.Plan != "") {
		return deployRequest{}, errors.New("send either allow_destructive true (to plan a rollback of the latest migration) or plan (a plan id to roll back once approved), not both and not neither")
	}
	if in.Plan != "" {
		if err := planIDOf(in.Plan); err != nil {
			return deployRequest{}, err
		}
		return deployRequest{method: http.MethodPost, path: "/schema/rollback", body: schemaRollbackBody{Plan: in.Plan}}, nil
	}
	return deployRequest{method: http.MethodPost, path: "/schema/rollback", body: schemaRollbackBody{AllowDestructive: true}, long: true}, nil
}

func functionSourceRequest(in functionSourceInput) (deployRequest, error) {
	name, err := functionNameOf(in.Name)
	if err != nil {
		return deployRequest{}, err
	}
	version := in.Version
	if version == "" {
		version = "live"
	}
	if version != "live" && version != "previous" && !isKeptVersion(version) {
		return deployRequest{}, errors.New("version must be live, previous, or a kept version number such as 3 (list_function_versions returns them)")
	}
	return deployRequest{method: http.MethodGet, path: "/functions/" + url.PathEscape(name) + "/source", query: url.Values{"version": {version}}}, nil
}

// maxKeptVersion is the largest version number the control plane takes (MAX_VERSION in
// src/services/edge-functions/function-versions-sql.ts in the cloud repo); a larger one is refused here.
const maxKeptVersion = 999_999_999

// isKeptVersion is whether text is a version number as the control plane reads one: 1 to maxKeptVersion
// in plain digits, so 0, 1e3, 0x10, +3 and 03 are refused here.
func isKeptVersion(text string) bool {
	n, err := strconv.Atoi(text)
	return err == nil && n >= 1 && n <= maxKeptVersion && strconv.Itoa(n) == text
}

// functionNameOf is the function name a call names, once it is plain enough to be one path segment.
func functionNameOf(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !plainIdentifier.MatchString(name) {
		return "", errors.New("name is required: the function's name, letters, digits, dash and underscore only")
	}
	return name, nil
}

func functionVersionsRequest(in functionVersionsInput) (deployRequest, error) {
	name, err := functionNameOf(in.Name)
	if err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodGet, path: "/functions/" + url.PathEscape(name) + "/versions"}, nil
}

// functionsRollbackBody is what rollback_functions sends: a function and a kept version, or a plan id.
type functionsRollbackBody struct {
	Name    string `json:"name,omitempty"`
	Version int    `json:"version,omitempty"`
	Plan    string `json:"plan,omitempty"`
}

func rollbackFunctionsRequest(in rollbackFunctionsInput) (deployRequest, error) {
	asksForVersion := in.Name != "" || in.Version != 0
	if asksForVersion == (in.Plan != "") {
		return deployRequest{}, errors.New("send either name and version (to plan the rollback) or plan (a plan id to apply once approved), not both and not neither")
	}
	if in.Plan != "" {
		if err := planIDOf(in.Plan); err != nil {
			return deployRequest{}, err
		}
		return deployRequest{method: http.MethodPost, path: "/functions/rollback", body: functionsRollbackBody{Plan: in.Plan}}, nil
	}
	name, err := functionNameOf(in.Name)
	if err != nil {
		return deployRequest{}, err
	}
	if in.Version < 1 || in.Version > maxKeptVersion {
		return deployRequest{}, errors.New("version is required: a kept version number from list_function_versions, from 1 to 999999999")
	}
	return deployRequest{method: http.MethodPost, path: "/functions/rollback", body: functionsRollbackBody{Name: name, Version: in.Version}, long: true}, nil
}

func deployFunctionsRequest(in deployFunctionsInput) (deployRequest, error) {
	if (len(in.Functions) == 0) == (in.Plan == "") {
		return deployRequest{}, errors.New("send either functions (to plan and deploy them) or plan (a plan id to deploy once approved), not both and not neither")
	}
	body := struct {
		Functions []functionBundle `json:"functions,omitempty"`
		Plan      string           `json:"plan,omitempty"`
	}{in.Functions, in.Plan}
	if in.Plan != "" {
		if err := planIDOf(in.Plan); err != nil {
			return deployRequest{}, err
		}
	}
	return deployRequest{method: http.MethodPost, path: "/functions/deploy", body: body, long: in.Plan == ""}, nil
}

func getPlanRequest(in planInput) (deployRequest, error) {
	if err := planIDOf(in.Plan); err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodGet, path: "/plans/" + url.PathEscape(in.Plan)}, nil
}

// maxListedPlans is the most plans one list_deploy_plans call returns (PLAN_LIST_MAX in the cloud repo's services/deploy-plans.ts).
const maxListedPlans = 50

func listPlansRequest(in listPlansInput) (deployRequest, error) {
	query := url.Values{}
	if in.Kind != "" {
		if in.Kind != "schema" && in.Kind != "functions" && in.Kind != "site" && in.Kind != "cors_origins" {
			return deployRequest{}, errors.New("kind must be schema, functions, site or cors_origins, or left out for every kind")
		}
		query.Set("kind", in.Kind)
	}
	if in.Limit < 0 || in.Limit > maxListedPlans {
		return deployRequest{}, errors.New("limit must be from 1 to 50, or left out for 10")
	}
	if in.Limit > 0 {
		query.Set("limit", strconv.Itoa(in.Limit))
	}
	return deployRequest{method: http.MethodGet, path: "/plans", query: query}, nil
}

// planIDOf refuses a plan id that is not one segment of plain characters, before it is placed in a path.
func planIDOf(id string) error {
	if !plainIdentifier.MatchString(id) {
		return errors.New("plan is required: the plan id that plan_schema_change, deploy_functions or rollback_functions returned")
	}
	return nil
}
