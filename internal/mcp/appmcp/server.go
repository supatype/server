package appmcp

import (
	"context"
	"encoding/json"
	"net/url"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/studioauth"
)

// offMessage is what a client reads on initialize when the app MCP is not on for the project.
const offMessage = "app_mcp_off: the app MCP is off for this project, so there are no tools to call. " +
	"The app's developer turns it on with mcp.app.enabled in supatype.config.ts and a push."

const resourcePrefix = "supatype://models/"

// capabilities are always advertised, so a client can list tools and resources and read an empty
// answer, rather than a method-not-found, when there is nothing exposed.
func capabilities() *sdk.ServerCapabilities {
	return &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}, Resources: &sdk.ResourceCapabilities{}}
}

// newOffServer answers a project whose app MCP is off: no tools, and a message on initialize.
func newOffServer() *sdk.Server {
	return sdk.NewServer(
		&sdk.Implementation{Name: "supatype-app-mcp", Version: "0.1.0"},
		&sdk.ServerOptions{Instructions: offMessage, Capabilities: capabilities()},
	)
}

// newServer builds the MCP server for one caller: whoami, the tools of each exposed model that the
// caller's scopes allow, the custom tools, and a resource per model. A write tool is not listed for a token
// that only has mcp:read.
func newServer(ts toolSet, c mcpserver.Caller, mf Manifest) *sdk.Server {
	s := sdk.NewServer(
		&sdk.Implementation{Name: "supatype-app-mcp", Title: mf.Name, Version: "0.1.0"},
		&sdk.ServerOptions{Instructions: mf.Instructions, Capabilities: capabilities()},
	)
	ts.add(s, c, whoamiSpec(c))
	for _, m := range mf.Models {
		specs := modelSpecs(ts, c, m)
		for _, spec := range specs {
			ts.add(s, c, spec)
		}
		addModelResource(s, m, specs)
	}
	for _, spec := range toolSpecs(ts, c, mf) {
		ts.add(s, c, spec)
	}
	return s
}

// modelSpecs are the tools of one model that the caller's scopes allow.
func modelSpecs(ts toolSet, c mcpserver.Caller, m Model) []toolSpec {
	var specs []toolSpec
	if m.Has(OpRead) && c.Perms.Read {
		specs = append(specs, listSpec(ts, c, m), getSpec(ts, c, m))
	}
	if !c.Perms.Write {
		return specs
	}
	if m.Has(OpCreate) {
		specs = append(specs, createSpec(ts, c, m))
	}
	if m.Has(OpUpdate) {
		specs = append(specs, updateSpec(ts, c, m))
	}
	if m.bulkEnabled() {
		specs = append(specs, bulkSpec(ts, c, m))
	}
	if m.Has(OpDelete) {
		specs = append(specs, deleteSpec(ts, c, m))
	}
	if m.Has(OpPublish) && m.Versions && publishKeyCollision(m) == nil {
		specs = append(specs, publishSpec(ts, c, m))
	}
	return specs
}

// resourceField is a field as the model's resource shows it.
type resourceField struct {
	Name        string  `json:"name"`
	Type        string  `json:"type"`
	Writable    bool    `json:"writable"`
	Required    bool    `json:"required"`
	Nullable    bool    `json:"mayBeNull,omitempty"`
	Enum        []any   `json:"enum,omitempty"`
	Description *string `json:"description,omitempty"`
}

// resourceDoc is the exposed shape of a model, from the manifest and nothing else.
type resourceDoc struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Operations  []string        `json:"operations"`
	Key         []string        `json:"key"`
	Fields      []resourceField `json:"fields"`
	Tools       []string        `json:"tools"`
}

// addModelResource adds supatype://models/<name>, the model's exposed shape and its tools.
func addModelResource(s *sdk.Server, m Model, specs []toolSpec) {
	doc := resourceDoc{Name: m.Model, Description: m.Description, Operations: m.Operations, Key: m.Key, Tools: []string{}}
	for _, f := range m.Fields {
		doc.Fields = append(doc.Fields, resourceField{
			Name: f.Name, Type: f.Type, Writable: f.Writable, Required: f.Required, Nullable: !f.Readable,
			Enum: f.Enum, Description: f.Description,
		})
	}
	for _, spec := range specs {
		doc.Tools = append(doc.Tools, spec.name)
	}
	uri := resourcePrefix + url.PathEscape(m.Model)
	body, _ := json.MarshalIndent(doc, "", "  ")
	s.AddResource(&sdk.Resource{
		URI: uri, Name: m.Model, Description: m.Description, MIMEType: "application/json",
	}, func(_ context.Context, _ *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: uri, MIMEType: "application/json", Text: string(body)}}}, nil
	})
}

// whoamiSpec tells the agent whose data it holds. It needs no data call: the gateway's verify
// already answered it.
func whoamiSpec(c mcpserver.Caller) toolSpec {
	return toolSpec{
		title: "Who am I",
		name:  "whoami", description: "Who is signed in: the user's id and email, and what this connection may do. Call it to know whose data you are working with.",
		hints: hints(true, false, false), schema: emptySchema, op: OpRead,
		run: func(context.Context, toolArgs) (any, error) {
			return whoami{ID: c.Sub, Email: c.Email, ClientID: c.ClientID, Scopes: scopesOf(c.Perms)}, nil
		},
	}
}

type whoami struct {
	ID       string   `json:"id"`
	Email    string   `json:"email"`
	ClientID string   `json:"client_id"`
	Scopes   []string `json:"scopes"`
}

func scopesOf(p studioauth.StudioPermissions) []string {
	scopes := []string{}
	if p.Read {
		scopes = append(scopes, ScopeRead)
	}
	if p.Write {
		scopes = append(scopes, ScopeWrite)
	}
	return scopes
}
