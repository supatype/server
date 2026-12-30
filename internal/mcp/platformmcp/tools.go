package platformmcp

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// callState is what one request's tool calls tell the HTTP layer. A call the control plane refused
// the token for cannot change the status of a response already being written, so the handler holds
// the response back and answers 401 itself.
type callState struct{ tokenRefused atomic.Bool }

// busyMessage is what a call is refused with when its token already has the most calls it may have
// in flight.
const busyMessage = "too many tool calls in flight for this account, retry shortly"

// tools is what the platform MCP's tools share, built once. Nothing in it belongs to a request:
// the caller is read from each call's own request.
type tools struct {
	cp    controlPlane
	frame mcpserver.Frame[string]
	// groups are the deploy tool groups this deployment includes.
	groups []deployGroup
}

type organisation struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

type projectSummary struct {
	Ref            string `json:"ref"`
	Slug           string `json:"slug"`
	Name           string `json:"name"`
	OrganisationID string `json:"organisationId"`
	Region         string `json:"region"`
	Tier           string `json:"tier"`
	Status         string `json:"status"`
}

type environment struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	APIURL string `json:"apiUrl"`
}

type projectDetail struct {
	projectSummary
	Environments []environment `json:"environments"`
}

type listOrganisationsInput struct{}

type listOrganisationsOutput struct {
	Organisations []organisation `json:"organisations"`
}

type listProjectsInput struct {
	Organisation string `json:"organisation,omitempty" jsonschema:"an organisation id, as list_organizations returns it. Omit to list the projects of every organisation you may see"`
}

type listProjectsOutput struct {
	Projects []projectSummary `json:"projects"`
}

type getProjectInput struct {
	Project     string `json:"project" jsonschema:"the project ref or slug, as list_projects returns it"`
	Environment string `json:"environment,omitempty" jsonschema:"an environment name. Omit to see every environment"`
}

type getProjectOutput struct {
	Project projectDetail `json:"project"`
}

const accountRoutes = "/internal/mcp/account"

// access is how much of the platform MCP a token is shown.
type access int

const (
	accessRead access = iota
	accessWrite
	accessDeploy
)

func newServer(e tools, data dataTools, level access) *sdk.Server {
	// This server is stateless and its tool list never changes, so tools.listChanged is not
	// advertised. Otherwise a subscriptions/listen request is accepted and blocks forever waiting
	// for a notification that can never be sent.
	s := sdk.NewServer(&sdk.Implementation{Name: "supatype-platform-mcp", Version: "0.1.0"}, serverOptions(level, e.groups))
	closed := false
	readOnly := &sdk.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &closed, OpenWorldHint: &closed}

	sdk.AddTool(s, mcpserver.NewTool("list_organizations", "List organisations",
		"List the organisations you may see: the ones the user chose when they connected, that they still belong to.", readOnly),
		account(e, "list_organizations", plain(organisationsRoute),
			func(d []organisation) listOrganisationsOutput {
				return listOrganisationsOutput{Organisations: nonNil(d)}
			}))

	sdk.AddTool(s, mcpserver.NewTool("list_projects", "List projects",
		"List projects, with their ref, slug, region, tier and status. Pass an organisation id to list one organisation's projects.", readOnly),
		account(e, "list_projects", plain(projectsRoute),
			func(d []projectSummary) listProjectsOutput { return listProjectsOutput{Projects: nonNil(d)} }))

	sdk.AddTool(s, mcpserver.NewTool("get_project", "Get a project",
		"Get one project by ref or slug: its region, tier, status and environments with their API URLs. It never returns keys or database URLs.", readOnly),
		account(e, "get_project", projectRoute,
			func(d projectDetail) getProjectOutput { return getProjectOutput{Project: d} }))
	data.register(s, level == accessRead)
	if level == accessDeploy {
		registerDeployTools(s, e)
		registerDeployResources(s, e)
	}
	return s
}

// serverOptions advertise tools, and to a token that may deploy also the tool groups' instructions and, when a
// group has any, resources.
func serverOptions(level access, groups []deployGroup) *sdk.ServerOptions {
	opts := &sdk.ServerOptions{Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}}}
	if level == accessDeploy {
		opts.Instructions = deployInstructions(groups)
		if slices.ContainsFunc(groups, func(g deployGroup) bool { return len(g.resources) > 0 }) {
			opts.Capabilities.Resources = &sdk.ResourceCapabilities{}
		}
	}
	return opts
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// plain is a route that has no input to refuse.
func plain[In any](route func(In) string) func(In) (string, error) {
	return func(in In) (string, error) { return route(in), nil }
}

func organisationsRoute(listOrganisationsInput) string { return accountRoutes + "/organisations" }

func projectsRoute(in listProjectsInput) string {
	q := url.Values{}
	if org := strings.TrimSpace(in.Organisation); org != "" {
		q.Set("organisation", org)
	}
	return targetFor(accountRoutes+"/projects", q)
}

func projectRoute(in getProjectInput) (string, error) {
	ref := strings.TrimSpace(in.Project)
	if ref == "" {
		return "", errors.New("project is required: pass the ref or slug that list_projects returned")
	}
	q := url.Values{}
	if env := strings.TrimSpace(in.Environment); env != "" {
		q.Set("environment", env)
	}
	return targetFor(accountRoutes+"/projects/"+url.PathEscape(ref), q), nil
}

// account is a tool body that calls one control plane route as the caller. It follows the rules
// every call follows: one audit line whatever happened, a panic becomes a tool error, and a token
// already at its cap of calls in flight is turned away at once. Nothing is counted for metering:
// account tools touch no project. The caller is read from the call's own request.
func account[In, Out, T any](e tools, tool string, route func(In) (string, error), build func(T) Out) sdk.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, req *sdk.CallToolRequest, in In) (*sdk.CallToolResult, Out, error) {
		res, out := guarded(e, req, tool, func(id identity, entry *mcpserver.AuditEntry) (*sdk.CallToolResult, Out) {
			data, err := lookup[In, T](ctx, e, id, in, route, entry)
			if err != nil {
				var zero Out
				return mcpserver.ToolError(err), zero
			}
			return nil, build(data)
		})
		return res, out, nil
	}
}

// guarded runs one tool call under the call frame: it reads the caller from the request, opens the audit
// entry, and runs body with the in-flight limit and the panic guard. A call with no verified caller is refused.
func guarded[Out any](e tools, req *sdk.CallToolRequest, tool string, body func(identity, *mcpserver.AuditEntry) (*sdk.CallToolResult, Out)) (*sdk.CallToolResult, Out) {
	id, ok := callerOf(req)
	if !ok {
		var zero Out
		return mcpserver.ToolError(errors.New("no verified identity on this call")), zero
	}
	entry := mcpserver.AuditEntry{
		Sub: id.Sub, ClientID: id.ClientID, Tenant: proofTenant, Tool: tool,
		Surface: mcpserver.SurfacePlatform, Result: mcpserver.ResultOK,
	}
	return mcpserver.Guard(e.frame, id.Key, entry, func(entry *mcpserver.AuditEntry) (*sdk.CallToolResult, Out) {
		return body(id, entry)
	})
}

// callerOf is the identity the bearer check attached to the request a call arrived on.
func callerOf(req *sdk.CallToolRequest) (identity, bool) {
	if req == nil || req.Extra == nil {
		return identity{}, false
	}
	return identityOf(req.Extra.TokenInfo)
}

// lookup calls the route and records the verified subject and the result on the audit entry.
func lookup[In, T any](ctx context.Context, e tools, id identity, in In, route func(In) (string, error), entry *mcpserver.AuditEntry) (T, error) {
	var data T
	target, err := route(in)
	if err != nil {
		entry.Result = mcpserver.ResultDenied
		return data, err
	}
	subject, err := fetch(ctx, e.cp, id.Token, target, &data)
	if subject != "" {
		entry.Sub = subject
	}
	if err == nil {
		err = confirmSubject(id, subject)
	}
	if err != nil {
		recordFailure(id, entry, err)
	}
	return data, err
}

func resultOf(err error) string {
	var r refusal
	if errors.Is(err, ErrTokenRefused) || (errors.As(err, &r) && r.denied) {
		return mcpserver.ResultDenied
	}
	return mcpserver.ResultError
}
