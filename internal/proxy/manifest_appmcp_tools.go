package proxy

import (
	"encoding/json"
	"slices"
)

// The kinds of a custom tool's backing, as the manifest spells them.
const (
	ToolBackingFunction = "function"
	ToolBackingSQL      = "sql"
)

// AppMCPTool is one custom tool the app MCP serves beside the generated ones (Phase-15.6 phase 3, spec
// section 3). The monorepo's ManifestMcpTool is the other side of this type.
type AppMCPTool struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Backing     AppMCPToolBacking `json:"backing"`
	// Input is the tool's JSON Schema as push wrote it, kept as written so the MCP lists exactly what the
	// developer declared. The gateway reads it again to check a call's arguments.
	Input          json.RawMessage `json:"input"`
	Access         AppMCPAccess    `json:"access"`
	ReadOnly       bool            `json:"read_only"`
	Destructive    bool            `json:"destructive"`
	Confirm        bool            `json:"confirm"`
	MaxOutputBytes int             `json:"max_output_bytes"`
}

// AppMCPToolBacking is what runs a tool: a project function, or the Postgres function push made from
// the tool's SQL. Function is the function's name for both kinds, the schema-qualified name for sql.
type AppMCPToolBacking struct {
	Kind     string          `json:"kind"`
	Function string          `json:"function"`
	Args     []AppMCPToolArg `json:"args,omitempty"`
}

// AppMCPToolArg is one argument of a SQL tool's function, in call order.
type AppMCPToolArg struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// The kinds of a tool's access rule.
const (
	AccessPublic   = "public"
	AccessLoggedIn = "logged_in"
	AccessRole     = "role"
	AccessAny      = "any"
	AccessAll      = "all"
	AccessNot      = "not"
)

// AppMCPAccess is who may call a tool: `{kind: public | logged_in | role{roles} | any{rules} |
// all{rules} | not{rule}}`.
type AppMCPAccess struct {
	Kind  string         `json:"kind"`
	Roles []string       `json:"roles,omitempty"`
	Rules []AppMCPAccess `json:"rules,omitempty"`
	Rule  *AppMCPAccess  `json:"rule,omitempty"`
}

// AppMCPToolView is a tool as GET /app-mcp/models shows it to the MCP: what it needs to list and call
// the tool, and not what it runs on or who may call it, which only the gateway judges.
type AppMCPToolView struct {
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	Input          json.RawMessage `json:"input"`
	ReadOnly       bool            `json:"read_only"`
	Destructive    bool            `json:"destructive"`
	Confirm        bool            `json:"confirm"`
	MaxOutputBytes int             `json:"max_output_bytes"`
}

// View is the tool as the MCP sees it.
func (t AppMCPTool) View() AppMCPToolView {
	return AppMCPToolView{
		Name: t.Name, Description: t.Description, Input: t.Input, ReadOnly: t.ReadOnly,
		Destructive: t.Destructive, Confirm: t.Confirm, MaxOutputBytes: t.MaxOutputBytes,
	}
}

// Tool is the declared custom tool called name, whether or not it is switched off.
func (a *AppMCP) Tool(name string) (AppMCPTool, bool) {
	for _, t := range a.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return AppMCPTool{}, false
}

// ToolDisabled reports whether the runtime switch turns the tool off, by its name or by "*". A tool is
// all or nothing, so only the value "all" counts: a list of operations is for models.
func (a *AppMCP) ToolDisabled(name string) bool {
	for _, key := range []string{name, "*"} {
		if d, ok := a.DisabledOperations[key]; ok && d.All {
			return true
		}
	}
	return false
}

// ToolAllowed reports whether the app MCP serves the tool: declared by the schema and not switched off.
func (a *AppMCP) ToolAllowed(name string) bool {
	_, ok := a.Tool(name)
	return ok && !a.ToolDisabled(name)
}

// ServedTools is the custom tools the app MCP may show, in schema order, leaving out any that is
// switched off. A SQL tool needs the transaction path, so sqlAvailable false leaves those out too.
func (a *AppMCP) ServedTools(sqlAvailable bool) []AppMCPToolView {
	out := make([]AppMCPToolView, 0, len(a.Tools))
	for _, t := range a.Tools {
		if a.ToolDisabled(t.Name) || (t.Backing.Kind == ToolBackingSQL && !sqlAvailable) {
			continue
		}
		out = append(out, t.View())
	}
	return out
}

func cloneTools(tools []AppMCPTool) []AppMCPTool {
	out := slices.Clone(tools)
	for i := range out {
		out[i].Backing.Args = slices.Clone(out[i].Backing.Args)
		out[i].Input = slices.Clone(out[i].Input)
	}
	return out
}
