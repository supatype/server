package platformmcp

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// builderRoutes is where the control plane's app builder routes are. Every tool is
// <builderRoutes>/tools/<tool>: the project travels in the body, because most calls are about a builder
// session, whose environment the control plane already holds.
const builderRoutes = "/internal/mcp/builder"

// builderInstructions is what a client that may deploy reads on initialize.
const builderInstructions = "The builder tools (start_build and the tools that take a session) build a web app, brochure site or mobile app on one of the person's Supatype projects. " +
	"Start by reading the resource supatype://builder/capabilities, or calling list_capabilities: it says what Supatype does itself, which recipe to follow, and what it does not do, so you never build by hand what the platform already has. " +
	"Call start_build once and pass its session to the other builder tools. Edit files with write_file and edit_file, check them with start_check and then get_check, and look at the preview. " +
	"Change the backend with the schema, function and record tools, not by hand. plan_publish publishes the working copy. " +
	"A change that waits for a person answers with a link to approve it in Studio: show the person the link and wait. You cannot approve it, and no tool reads or writes a secret value."

// builderRef names what a builder call is about.
type builderRef struct {
	Project     string `json:"project"`
	Environment string `json:"environment,omitempty"`
	Session     string `json:"session,omitempty"`
}

// builderBody is what every builder tool sends.
type builderBody struct {
	builderRef
	Input any `json:"input"`
}

// builderInput is a tool's arguments: what the call is about, and what the tool itself takes.
type builderInput interface {
	builderCall() (builderRef, any, error)
}

// inProject names a project, for a tool that is about no one environment or session.
type inProject struct {
	Project string `json:"project" jsonschema:"the project, as list_projects returns it: its ref or slug"`
}

// inSession names a builder session and its project.
type inSession struct {
	Project string `json:"project" jsonschema:"the project the session was started on: its ref or slug"`
	Session string `json:"session" jsonschema:"the session id start_build returned"`
}

// builderCallOf checks what every call names, then the tool's own check.
func builderCallOf(ref builderRef, input any, problem error) (builderRef, any, error) {
	ref.Project = strings.TrimSpace(ref.Project)
	if !plainIdentifier.MatchString(ref.Project) {
		return ref, nil, errors.New("project is required: pass the ref or slug that list_projects returned")
	}
	return ref, input, problem
}

func (p inProject) call(input any, problem error) (builderRef, any, error) {
	return builderCallOf(builderRef{Project: p.Project}, input, problem)
}

func (s inSession) call(input any, problem error) (builderRef, any, error) {
	if !plainIdentifier.MatchString(s.Session) {
		return builderRef{}, nil, errors.New("session is required: the session id that start_build returned")
	}
	return builderCallOf(builderRef{Project: s.Project, Session: s.Session}, input, problem)
}

// inEnvironment is a call that names its environment, checked as the deploy tools check theirs.
func inEnvironment(on onEnvironment, input any, problem error) (builderRef, any, error) {
	env := strings.TrimSpace(on.Environment)
	if !slices.Contains(deployEnvironments, env) {
		return builderRef{}, nil, fmt.Errorf("environment is required and must be one of %s", strings.Join(deployEnvironments, ", "))
	}
	return builderCallOf(builderRef{Project: on.Project, Environment: env}, input, problem)
}

// required refuses an argument that is empty.
func required(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", name)
	}
	return nil
}

// builderRequest is the one call a builder tool makes.
func builderRequest(tool string, in builderInput) (deployRequest, error) {
	ref, input, err := in.builderCall()
	if err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodPost, path: builderRoutes + "/tools/" + url.PathEscape(tool), body: builderBody{builderRef: ref, Input: input}}, nil
}
