package platformmcp

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// deployRequest is one call to a deploy route: the path under the project and environment, and a body
// for the methods that carry one.
type deployRequest struct {
	method string
	path   string
	query  url.Values
	body   any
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
	return deployRequest{method: http.MethodPost, path: "/schema/plan", body: in.planBody}, nil
}

func applyRequest(in applyPlanInput) (deployRequest, error) {
	if err := planIDOf(in.Plan); err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodPost, path: "/schema/apply", body: in.planRef}, nil
}

func functionSourceRequest(in functionSourceInput) (deployRequest, error) {
	name := strings.TrimSpace(in.Name)
	if !plainIdentifier.MatchString(name) {
		return deployRequest{}, errors.New("name is required: the function's name, letters, digits, dash and underscore only")
	}
	version := in.Version
	if version == "" {
		version = "live"
	}
	if version != "live" && version != "previous" {
		return deployRequest{}, errors.New("version must be live or previous")
	}
	return deployRequest{method: http.MethodGet, path: "/functions/" + url.PathEscape(name) + "/source", query: url.Values{"version": {version}}}, nil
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
	return deployRequest{method: http.MethodPost, path: "/functions/deploy", body: body}, nil
}

func getPlanRequest(in getPlanInput) (deployRequest, error) {
	if err := planIDOf(in.Plan); err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodGet, path: "/plans/" + url.PathEscape(in.Plan)}, nil
}

// planIDOf refuses a plan id that is not one segment of plain characters, before it is placed in a path.
func planIDOf(id string) error {
	if !plainIdentifier.MatchString(id) {
		return errors.New("plan is required: the plan id that plan_schema_change or deploy_functions returned")
	}
	return nil
}
