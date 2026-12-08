package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type platformRig struct {
	cs    *sdk.ClientSession
	up    *fakeUpstream
	audit *recordingAuditor
}

// platformResolver maps the project a call names to the role its caller holds there.
func platformResolver(roles map[string]string) CallerResolver {
	return func(_ context.Context, req *sdk.CallToolRequest) (Caller, error) {
		var args struct {
			Project string `json:"project"`
		}
		if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
			return Caller{}, err
		}
		role, ok := roles[args.Project]
		if !ok {
			return Caller{}, fmt.Errorf("no project %q", args.Project)
		}
		perms, _ := permsFor(role)
		tenant := Tenant(args.Project)
		id := Identity{Project: projectOf(tenant), Sub: "u1", ClientID: "client-1", Token: testToken, TenantHeaders: kongHeaders(tenant)}
		return Caller{Identity: id, Role: role, Perms: perms}, nil
	}
}

func newPlatformRig(t *testing.T, roles map[string]string) *platformRig {
	t.Helper()
	aud := &recordingAuditor{}
	up := &fakeUpstream{}
	d := DataDeps{Schema: dataModels(), Audit: aud, Clock: time.Now, Upstream: up}
	s := sdk.NewServer(&sdk.Implementation{Name: "platform-test", Version: "1"}, &sdk.ServerOptions{SchemaCache: schemaCache})
	RegisterPlatformDataTools(s, d, platformResolver(roles))
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return &platformRig{cs: cs, up: up, audit: aud}
}

func (r *platformRig) call(t *testing.T, tool string, args map[string]any) *sdk.CallToolResult {
	t.Helper()
	res, err := r.cs.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", tool, err)
	}
	return res
}

func inputSchemaOf(t *testing.T, tool *sdk.Tool) *jsonschema.Schema {
	t.Helper()
	raw, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return &s
}

// Every data tool is offered whatever the role, and takes the project it acts on.
func TestPlatformToolsTakeProjectAndEnvironment(t *testing.T) {
	r := newPlatformRig(t, map[string]string{"p1": "viewer"})
	res, err := r.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != len(toolSpecs) {
		t.Fatalf("platform lists %d tools, the service has %d", len(res.Tools), len(toolSpecs))
	}
	for _, tool := range res.Tools {
		s := inputSchemaOf(t, tool)
		if s.Properties["project"] == nil || s.Properties["environment"] == nil {
			t.Errorf("%s lacks project or environment: %v", tool.Name, s.Properties)
		}
		if len(s.Required) == 0 || s.Required[0] != "project" {
			t.Errorf("%s required = %v, want project first", tool.Name, s.Required)
		}
		for _, name := range s.Required {
			if name == "environment" {
				t.Errorf("%s requires environment", tool.Name)
			}
		}
		if s.Properties["elevated"] == nil {
			t.Errorf("%s lost its own properties", tool.Name)
		}
	}
}

// Merging into the platform's schemas must not touch the ones the project MCP lists.
func TestPlatformRegistrationLeavesProjectSchemasAlone(t *testing.T) {
	newPlatformRig(t, map[string]string{"p1": "admin"})
	for name, tool := range listedTools(t, "admin") {
		if s := inputSchemaOf(t, tool); s.Properties["project"] != nil || s.Properties["environment"] != nil {
			t.Errorf("project MCP tool %s took project or environment", name)
		}
	}
}

// The caller is found for each call, so two projects in one session act as their own caller.
func TestPlatformCallerIsResolvedPerCall(t *testing.T) {
	r := newPlatformRig(t, map[string]string{"alpha": "admin", "beta": "admin"})
	for _, project := range []string{"alpha", "beta"} {
		if res := r.call(t, "list_models", map[string]any{"project": project}); res.IsError {
			t.Fatalf("list_models on %s: %+v", project, res.Content)
		}
	}
	if len(r.audit.entries) != 2 || r.audit.entries[0].Tenant != "alpha" || r.audit.entries[1].Tenant != "beta" {
		t.Fatalf("audit tenants = %+v, want alpha then beta", r.audit.entries)
	}
}

// A call the resolver refuses never reaches the project and is audited without a tenant.
func TestPlatformRefusedResolutionRunsNothing(t *testing.T) {
	r := newPlatformRig(t, map[string]string{"alpha": "admin"})
	res := r.call(t, "list_records", map[string]any{"project": "ghost", "model": "posts"})
	if !res.IsError {
		t.Fatal("a project the resolver refuses must be a tool error")
	}
	if len(r.up.requests) != 0 {
		t.Fatalf("upstream saw %d requests, want none", len(r.up.requests))
	}
	if len(r.audit.entries) != 1 || r.audit.entries[0].Result != ResultDenied || r.audit.entries[0].Tenant != "" {
		t.Fatalf("audit = %+v, want one denied line with no tenant", r.audit.entries)
	}
}

// A role that lacks a capability is told so at call time, since the list could not be filtered.
func TestPlatformRoleWithoutCapabilityIsRefusedAtCallTime(t *testing.T) {
	r := newPlatformRig(t, map[string]string{"p1": "viewer"})
	res := r.call(t, "create_record", map[string]any{"project": "p1", "model": "posts", "values": map[string]any{"title": "x"}})
	if !res.IsError {
		t.Fatal("a viewer must not write")
	}
	if text := res.Content[0].(*sdk.TextContent).Text; text != ErrNoCapability.Error() {
		t.Fatalf("refusal = %q, want %q", text, ErrNoCapability.Error())
	}
	if len(r.up.requests) != 0 {
		t.Fatalf("upstream saw %d requests, want none", len(r.up.requests))
	}
}
