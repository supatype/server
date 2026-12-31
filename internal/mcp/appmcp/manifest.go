// Package appmcp is the app MCP: a Streamable HTTP MCP server at /mcp/v1 that the app's own end
// users connect to. Its tools are generated from the models the developer exposed in the schema,
// and every data call goes to the project's gateway as the signed-in user, so the app's access
// rules apply exactly as they do for the app's own client.
//
// It is a second handler of the cmd/mcp service and reuses the pieces of the Studio MCP
// (internal/mcp/mcpserver): tenancy, the gateway proof, the verify cache, the limiter, usage and
// audit. It is a pure resource server, holds no project secret and no signing key.
package appmcp

import (
	"encoding/json"
	"github.com/supatype/server/internal/proxy"
	"slices"
	"strings"
)

// Operation names, as the route manifest spells them (contract section 2).
const (
	OpRead    = "read"
	OpCreate  = "create"
	OpUpdate  = "update"
	OpDelete  = "delete"
	OpPublish = "publish"
)

// Field is one exposed field of a model.
type Field struct {
	Name string `json:"name"`
	// Type is the Postgres type name.
	Type string `json:"type"`
	// Readable is false only for a field with a field-level read rule: the value can come back null.
	Readable bool `json:"readable"`
	// Writable is false for owner columns, generated keys, server timestamps and computed fields.
	Writable bool `json:"writable"`
	// Required is true when an insert must supply it.
	Required bool `json:"required"`
	// Enum lists the allowed values of a union or enum field.
	Enum        []any   `json:"enum"`
	Description *string `json:"description"`
	// Kind is KindRichText or KindBlocks for a json column that holds one. Blocks are the block types it
	// allows, with the names allowed one level down. Both are absent for any other field.
	Kind   string  `json:"kind"`
	Blocks []Block `json:"blocks"`
	// Localized says the value is stored { "<locale>": value }. Locales names the project's locales, when known.
	Localized bool     `json:"localized"`
	Locales   []string `json:"locales"`
}

// The kinds of a field whose value has a shape of its own, and the block types it allows. They are the
// gateway's own types: this package already reads the same manifest.
const (
	KindRichText = proxy.FieldKindRichText
	KindBlocks   = proxy.FieldKindBlocks
)

type (
	// Block is one block type a rich text or blocks field allows, with its own nested fields.
	Block = proxy.AppMCPBlock
	// NestedField is a rich text or blocks field inside a block.
	NestedField = proxy.AppMCPNestedField
)

// Model is one model the developer exposed.
type Model struct {
	Model         string   `json:"model"`
	Schema        string   `json:"schema"`
	Table         string   `json:"table"`
	Description   string   `json:"description"`
	ToolPrefix    string   `json:"tool_prefix"`
	Operations    []string `json:"operations"`
	Key           []string `json:"key"`
	Fields        []Field  `json:"fields"`
	ConfirmDelete bool     `json:"confirm_delete"`
	Versions      bool     `json:"versions"`
	// Drafts is true when the model withholds writes until they are published. Its live row is never
	// edited directly, so create and update go through the create_record and create_draft functions.
	// A manifest without the key reads as false.
	Drafts bool `json:"drafts"`
	// UpsertKey is the unique field the model's _bulk tool matches records by. Empty, there is no _bulk tool.
	UpsertKey string `json:"upsert_key"`
	// Children are the relations the model's create and update tools can write through. The gateway
	// leaves them out when its transaction path is off, so their presence is what lets the arguments be
	// offered. A manifest without the key reads as none.
	Children []Child `json:"children"`
	// nested is Children resolved against the rest of the manifest: the relations whose child model is
	// exposed, which are the ones the tools offer. Set by Manifest.resolveNested when the manifest is read, before it is cached.
	nested []nestedRel
}

// Child is one relation of a model that its create and update tools write through.
type Child struct {
	// Field is the parent's relation field, and the name of the argument.
	Field string `json:"field"`
	// Table and Schema find the child model in the manifest.
	Table  string `json:"table"`
	Schema string `json:"schema"`
	// ForeignKey are the child's columns that point at the parent, and References the parent's columns
	// they point at. The server fills the foreign key in, so a call never carries it.
	ForeignKey []string `json:"foreign_key"`
	References []string `json:"references"`
	// Ops are what the parent's tools may do to the children: create, update, delete.
	Ops []string `json:"ops"`
	// Max is the most children of this relation in one call.
	Max int `json:"max"`
	// Kind is "hasOne" for a detail row keyed by the parent. The app MCP offers lists only, so a has-one
	// is never turned into an argument. Absent means a list.
	Kind string `json:"kind"`
}

// UnmarshalJSON reads a model, where a missing confirm_delete means true, as it does in the project's
// manifest (proxy.AppMCPModel.ConfirmDelete): only an explicit false drops the confirm argument.
func (m *Model) UnmarshalJSON(data []byte) error {
	type plain Model
	p := plain{ConfirmDelete: true}
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*m = Model(p)
	return nil
}

// Manifest is the gateway's /app-mcp/models answer: what the app MCP serves.
type Manifest struct {
	Name         string  `json:"name"`
	Instructions string  `json:"instructions"`
	Models       []Model `json:"models"`
	// Tools are the custom tools, in the order the schema declared them.
	Tools []Tool `json:"tools"`
	// Limits are the caps the project asked for. Absent keys are the deployment default.
	Limits ManifestLimits `json:"limits"`
	// Line says the gateway makes calls wait their turn. A gateway from before it did leaves it out.
	Line proxy.AppMCPLine `json:"line"`
}

// Prefix is what the model's tool names start with: the developer's, else the table name.
func (m Model) Prefix() string {
	if m.ToolPrefix != "" {
		return m.ToolPrefix
	}
	return m.Table
}

// Has reports whether the model exposes the operation.
func (m Model) Has(op string) bool { return slices.Contains(m.Operations, op) }

// FieldNames are the exposed fields in schema order.
func (m Model) FieldNames() []string {
	names := make([]string, 0, len(m.Fields))
	for _, f := range m.Fields {
		names = append(names, f.Name)
	}
	return names
}

// Select is the explicit column list every data call asks for. The gateway refuses a select it
// cannot check, so the app MCP never sends none and never sends *.
func (m Model) Select() string { return strings.Join(m.FieldNames(), ",") }

// Field finds an exposed field by name.
func (m Model) Field(name string) (Field, bool) {
	for _, f := range m.Fields {
		if f.Name == name {
			return f, true
		}
	}
	return Field{}, false
}

// IsKey reports whether the field is part of the model's key.
func (m Model) IsKey(name string) bool { return slices.Contains(m.Key, name) }

// CreateFields are the fields a create may set.
func (m Model) CreateFields() []Field {
	return m.fieldsWhere(func(f Field) bool { return f.Writable })
}

// UpdateFields are the fields an update may set. A key column addresses the record, so it is left
// out even when the model lets a client choose it on create.
func (m Model) UpdateFields() []Field {
	return m.fieldsWhere(func(f Field) bool { return f.Writable && !m.IsKey(f.Name) })
}

func (m Model) fieldsWhere(keep func(Field) bool) []Field {
	var out []Field
	for _, f := range m.Fields {
		if keep(f) {
			out = append(out, f)
		}
	}
	return out
}

// tool is the name of the model's tool for a kind: list, get, create, update, delete or publish.
func (m Model) tool(kind string) string { return m.Prefix() + "_" + kind }

// aRecord is the model as one record in a sentence: "a Task record", or "an Invoice record" before a
// vowel. The TypeScript derivation words it the same way, and the golden file holds both to it.
func (m Model) aRecord() string {
	article := "a"
	if m.Model != "" && strings.ContainsRune("aeiouAEIOU", rune(m.Model[0])) {
		article = "an"
	}
	return article + " " + m.Model + " record"
}

// Tool is one custom tool as the gateway lists it: what the MCP needs to show and call it. What runs it
// and who may call it stay with the gateway, which judges every call.
type Tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Input is the tool's input schema as the developer declared it, without the confirm argument.
	Input       schema `json:"input"`
	ReadOnly    bool   `json:"read_only"`
	Destructive bool   `json:"destructive"`
	// Confirm is true when the tool asks the person first.
	Confirm bool `json:"confirm"`
	// MaxOutputBytes is the most one answer may hold. Zero means the default.
	MaxOutputBytes int `json:"max_output_bytes"`
}
