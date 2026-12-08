package platformmcp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// callState is what one request's tool calls tell the HTTP layer. A call the control plane refused
// the token for cannot change the status of a response already being written, so the handler holds
// the response back and answers 401 itself.
type callState struct{ tokenRefused atomic.Bool }

// toolEnv is what the tools of one request need.
type toolEnv struct {
	cp    controlPlane
	audit mcpserver.Auditor
	limit *mcpserver.InFlightLimiter
	clock func() time.Time
	state *callState
	id    identity
}

type Organisation struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

type ProjectSummary struct {
	Ref            string `json:"ref"`
	Slug           string `json:"slug"`
	Name           string `json:"name"`
	OrganisationID string `json:"organisationId"`
	Region         string `json:"region"`
	Tier           string `json:"tier"`
	Status         string `json:"status"`
}

type Environment struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	APIURL string `json:"apiUrl"`
}

type ProjectDetail struct {
	ProjectSummary
	Environments []Environment `json:"environments"`
}

type listOrganisationsInput struct{}

type listOrganisationsOutput struct {
	Organisations []Organisation `json:"organisations"`
}

type listProjectsInput struct {
	Organisation string `json:"organisation,omitempty" jsonschema:"an organisation id, as list_organizations returns it. Omit to list the projects of every organisation you may see"`
}

type listProjectsOutput struct {
	Projects []ProjectSummary `json:"projects"`
}

type getProjectInput struct {
	Project     string `json:"project" jsonschema:"the project ref or slug, as list_projects returns it"`
	Environment string `json:"environment,omitempty" jsonschema:"an environment name. Omit to see every environment"`
}

type getProjectOutput struct {
	Project ProjectDetail `json:"project"`
}

const accountRoutes = "/internal/mcp/account"

func newServer(e toolEnv) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "supatype-platform-mcp", Version: "0.1.0"}, nil)
	readOnly := &sdk.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(bool)}

	sdk.AddTool(s, mcpserver.NewTool("list_organizations", "List organisations",
		"List the organisations you may see: the ones the user chose when they connected, that they still belong to.", readOnly),
		account(e, "list_organizations",
			func(listOrganisationsInput) (string, error) { return accountRoutes + "/organisations", nil },
			func(d []Organisation) listOrganisationsOutput {
				return listOrganisationsOutput{Organisations: nonNil(d)}
			}))

	sdk.AddTool(s, mcpserver.NewTool("list_projects", "List projects",
		"List projects, with their ref, slug, region, tier and status. Pass an organisation id to list one organisation's projects.", readOnly),
		account(e, "list_projects", projectsRoute,
			func(d []ProjectSummary) listProjectsOutput { return listProjectsOutput{Projects: nonNil(d)} }))

	sdk.AddTool(s, mcpserver.NewTool("get_project", "Get a project",
		"Get one project by ref or slug: its region, tier, status and environments with their API URLs. It never returns keys or database URLs.", readOnly),
		account(e, "get_project", projectRoute,
			func(d ProjectDetail) getProjectOutput { return getProjectOutput{Project: d} }))
	return s
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func projectsRoute(in listProjectsInput) (string, error) {
	q := url.Values{}
	if org := strings.TrimSpace(in.Organisation); org != "" {
		q.Set("organisation", org)
	}
	return targetFor(accountRoutes+"/projects", q), nil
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
// every call follows: one audit line whatever happened, a panic becomes a tool error, and an account
// already at its cap of calls in flight is turned away at once. Nothing is counted for metering:
// account tools touch no project.
func account[In, Out, T any](e toolEnv, tool string, route func(In) (string, error), build func(T) Out) sdk.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, _ *sdk.CallToolRequest, in In) (res *sdk.CallToolResult, out Out, _ error) {
		start := e.clock()
		entry := mcpserver.AuditEntry{
			Sub: e.id.Sub, ClientID: e.id.ClientID, Tenant: proofTenant, Tool: tool,
			Surface: mcpserver.SurfacePlatform, Result: mcpserver.ResultOK,
		}
		defer func() {
			if recover() != nil {
				var zero Out
				res, out, entry.Result = toolError(fmt.Errorf("internal error in %s", tool)), zero, mcpserver.ResultError
			}
			entry.Duration = e.clock().Sub(start)
			e.audit.Record(entry)
		}()
		release, admitted := e.limit.Acquire(e.id.Key)
		if !admitted {
			entry.Result = mcpserver.ResultThrottled
			return toolError(errors.New(mcpserver.BusyMessage)), out, nil
		}
		defer release()
		data, err := lookup[In, T](ctx, e, in, route, &entry)
		if err != nil {
			return toolError(err), out, nil
		}
		return nil, build(data), nil
	}
}

// lookup calls the route and records the verified subject and the result on the audit entry.
func lookup[In, T any](ctx context.Context, e toolEnv, in In, route func(In) (string, error), entry *mcpserver.AuditEntry) (T, error) {
	var data T
	target, err := route(in)
	if err != nil {
		entry.Result = mcpserver.ResultDenied
		return data, err
	}
	subject, err := fetch(ctx, e.cp, e.id.Token, target, &data)
	if subject != "" {
		entry.Sub = subject
	}
	if err == nil && (subject == "" || (e.id.Sub != "" && subject != e.id.Sub)) {
		err = refusal{denied: true, message: "The account service did not confirm who you are as the signed-in user. Ask the user to reconnect."}
	}
	if err != nil {
		entry.Result = resultOf(err)
		if errors.Is(err, ErrTokenRefused) {
			e.state.tokenRefused.Store(true)
		}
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

// toolError reports a failure inside the result, where the agent can read it and correct itself.
func toolError(err error) *sdk.CallToolResult {
	return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: err.Error()}}}
}
