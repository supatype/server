package proxy

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/supatype/server/internal/recordkey"
)

// AppMCP is the manifest's `mcp_app` key: what the app MCP exposes of this project, written by
// `supatype push` (Phase-15.6-App-MCP-Contract section 2). Absent means the app MCP is off.
//
// The gateway enforces it on every app MCP call to /rest/v1, so a bug in the MCP's own tool code
// cannot reach past what the developer declared.
type AppMCP struct {
	Enabled      bool   `json:"enabled"`
	Name         string `json:"name,omitempty"`
	Instructions string `json:"instructions,omitempty"`
	ConsentURL   string `json:"consent_url,omitempty"`
	// DynamicRegistration is a pointer so that a manifest that says nothing reads as the default, true.
	DynamicRegistration *bool `json:"dynamic_registration,omitempty"`
	// DisabledOperations is the narrow-only runtime switch: it can remove what Models declare and
	// never add to it.
	DisabledOperations map[string]DisabledOps `json:"disabled_operations,omitempty"`
	Models             []AppMCPModel          `json:"models"`
	// Tools are the custom tools, in schema order. Absent when the schema declares none.
	Tools []AppMCPTool `json:"tools,omitempty"`
	// Limits are the caps this project asks for on its app MCP (contract section 8.4). The MCP service
	// holds each to its platform ceiling.
	Limits *AppMCPLimits `json:"limits,omitempty"`
}

// DynamicRegistrationEnabled reports whether dynamic client registration is on. An entry that says
// nothing reads as the default, true, as the app MCP contract and the config both state it.
func (a *AppMCP) DynamicRegistrationEnabled() bool {
	return a == nil || a.DynamicRegistration == nil || *a.DynamicRegistration
}

// AppMCPLimits is `mcp_app.limits`. A key that is absent, or below 1, is the deployment default.
type AppMCPLimits struct {
	PerUserInFlight    int `json:"per_user_in_flight,omitempty"`
	PerUserPerMinute   int `json:"per_user_per_minute,omitempty"`
	PerProjectInFlight int `json:"per_project_in_flight,omitempty"`
}

// ModelsAnswer is the body of GET /app-mcp/models: what the MCP serves, and the caps the project asks for.
// sqlTools says whether this server can run SQL tools, which are left out when it cannot.
func (a *AppMCP) ModelsAnswer(sqlTools bool) map[string]any {
	out := map[string]any{"name": a.Name, "instructions": a.Instructions, "models": a.Served(), "tools": a.ServedTools(sqlTools)}
	if a.Limits != nil {
		out["limits"] = a.Limits
	}
	return out
}

// AppMCPModel is one model the developer opted in to the app MCP.
type AppMCPModel struct {
	Model       string        `json:"model"`
	Schema      string        `json:"schema,omitempty"`
	Table       string        `json:"table"`
	Description string        `json:"description,omitempty"`
	ToolPrefix  string        `json:"tool_prefix,omitempty"`
	Operations  []string      `json:"operations"`
	Key         []string      `json:"key,omitempty"`
	Fields      []AppMCPField `json:"fields"`
	// ConfirmDelete is a pointer for the same reason as DynamicRegistration: absent means true.
	ConfirmDelete *bool `json:"confirm_delete,omitempty"`
	Versions      bool  `json:"versions"`
	// Drafts says the model withholds writes until they are published, so the app MCP writes it
	// through the create_record and create_draft functions. Absent means false.
	Drafts bool `json:"drafts"`
	// UpsertKey is the unique field a bulk call matches records by. Absent, the model has no _bulk tool.
	// Push refuses it on a model with drafts or versions; the gateway refuses it there too.
	UpsertKey string `json:"upsert_key,omitempty"`
	// Children are the HasMany relations a call to this model's create and update tools may write
	// through the parent (nested writes). Absent means none.
	Children []AppMCPChild `json:"children,omitempty"`
}

// AppMCPChild is one relation an agent can write through the parent's tools: the child table, the
// columns that tie it to the parent, and what may be done to it.
type AppMCPChild struct {
	// Field is the parent's relation field, and the key of the call's children object.
	Field string `json:"field"`
	// Kind is ChildHasMany or ChildHasOne. A manifest from before has-one children carries none, and every
	// child in it is a has-many: read it through IsHasOne.
	Kind   string `json:"kind,omitempty"`
	Table  string `json:"table"`
	Schema string `json:"schema,omitempty"`
	// ForeignKey are the child's columns that point at the parent's References, pairwise. The server fills
	// them from the parent; a call never sends them.
	ForeignKey []string `json:"foreign_key"`
	References []string `json:"references"`
	// Ops is what the parent's tools may do to these children: create, update and delete.
	Ops []string `json:"ops"`
	// Max is the most children of this relation in one call. Zero reads as the ceiling, AppMCPChildCeiling.
	Max int `json:"max"`
}

// AppMCPChildCeiling is the most rows of one relation a nested call may carry, and the most rows in
// the whole call, whatever a manifest declares. Zero or more than it reads as it (spec 6, rule 6).
const AppMCPChildCeiling = 50

// The kinds of a child relation.
const (
	ChildHasMany = "hasMany"
	ChildHasOne  = "hasOne"
)

// IsHasOne says the relation is one detail row keyed by the parent, not a list. An absent kind is an
// older manifest, which knew only lists.
func (c AppMCPChild) IsHasOne() bool { return c.Kind == ChildHasOne }

// EffectiveMax is the relation's cap: its declared Max, never above the ceiling, and 1 for a has-one.
func (c AppMCPChild) EffectiveMax() int {
	if c.IsHasOne() {
		return 1
	}
	if c.Max <= 0 || c.Max > AppMCPChildCeiling {
		return AppMCPChildCeiling
	}
	return c.Max
}

// KeyColumns are the child columns that name one child under its parent: the child model's key
// without the foreign key, which the server fills from the parent.
func (c AppMCPChild) KeyColumns(key []string) []string {
	return slices.DeleteFunc(slices.Clone(key), func(col string) bool { return slices.Contains(c.ForeignKey, col) })
}

// Child is the declared relation called field.
func (m AppMCPModel) Child(field string) (AppMCPChild, bool) {
	for _, c := range m.Children {
		if c.Field == field {
			return c, true
		}
	}
	return AppMCPChild{}, false
}

// AppMCPField is one exposed field of an AppMCPModel. Only exposed fields are listed.
type AppMCPField struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Readable    bool     `json:"readable"`
	Writable    bool     `json:"writable"`
	Required    bool     `json:"required"`
	Enum        []string `json:"enum"`
	Description *string  `json:"description"`
	// Kind is FieldKindRichText or FieldKindBlocks for a json column that holds one, and empty for any other
	// field. Blocks are the block types it allows. Both come from the stored admin config, not the route manifest.
	Kind   string        `json:"kind,omitempty"`
	Blocks []AppMCPBlock `json:"blocks,omitempty"`
	// Localized says the stored value is { "<locale>": value }, and Locales names the project's locales.
	Localized bool     `json:"localized,omitempty"`
	Locales   []string `json:"locales,omitempty"`
}

// DisabledOps is the operations switched off for one model, or all of them.
// In JSON it is a list of operations, or the string "all".
type DisabledOps struct {
	All        bool
	Operations []string
}

// UnmarshalJSON reads `["delete", ...]` or `"all"`. Anything else is read as "all": a switch that
// silently did nothing is the failure this exists to prevent, and failing the whole manifest load over
// it would take the project's other routes down with it. Turning the app MCP off is the safe reading.
func (d *DisabledOps) UnmarshalJSON(b []byte) error {
	var ops []string
	if err := json.Unmarshal(b, &ops); err != nil {
		*d = DisabledOps{All: true}
		return nil
	}
	*d = DisabledOps{Operations: ops}
	return nil
}

// MarshalJSON writes the form UnmarshalJSON reads.
func (d DisabledOps) MarshalJSON() ([]byte, error) {
	if d.All {
		return []byte(`"all"`), nil
	}
	return json.Marshal(d.Operations)
}

// Disabled reports whether op is switched off for model, by name or by the "*" entry.
func (a *AppMCP) Disabled(model, op string) bool {
	for _, key := range []string{model, "*"} {
		if d, ok := a.DisabledOperations[key]; ok && (d.All || slices.Contains(d.Operations, op)) {
			return true
		}
	}
	return false
}

// Allows reports whether the app MCP serves op on m: declared by the schema and not switched off.
func (a *AppMCP) Allows(m AppMCPModel, op string) bool {
	return slices.Contains(m.Operations, op) && !a.Disabled(m.Model, op)
}

// ModelForTable is the exposed model whose table is table, in schema. A model that records no
// schema is in the public one, as the manifest's own default says.
func (a *AppMCP) ModelForTable(schema, table string) (AppMCPModel, bool) {
	for _, m := range a.Models {
		if m.Table == table && (m.Schema == "" || m.Schema == schema) {
			return m, true
		}
	}
	return AppMCPModel{}, false
}

// Field is the exposed field called name.
func (m AppMCPModel) Field(name string) (AppMCPField, bool) {
	for _, f := range m.Fields {
		if f.Name == name {
			return f, true
		}
	}
	return AppMCPField{}, false
}

// Served is the manifest as the app MCP may show it: each model with only the operations that are
// still on, and no model left with none. The runtime switch is applied here and never reported on.
func (a *AppMCP) Served() []AppMCPModel {
	out := make([]AppMCPModel, 0, len(a.Models))
	for _, m := range a.Models {
		ops := make([]string, 0, len(m.Operations))
		for _, op := range m.Operations {
			if !a.Disabled(m.Model, op) {
				ops = append(ops, op)
			}
		}
		if len(ops) == 0 {
			continue
		}
		m.Operations = ops
		out = append(out, m)
	}
	return out
}

// cloneAppMCP is a copy no reload can write into.
func cloneAppMCP(a *AppMCP) *AppMCP {
	if a == nil {
		return nil
	}
	cp := *a
	cp.DisabledOperations = maps.Clone(a.DisabledOperations)
	cp.Models = slices.Clone(a.Models)
	cp.Tools = cloneTools(a.Tools)
	for i := range cp.Models {
		cp.Models[i].Operations = slices.Clone(cp.Models[i].Operations)
		cp.Models[i].Key = slices.Clone(cp.Models[i].Key)
		cp.Models[i].Fields = slices.Clone(cp.Models[i].Fields)
		cp.Models[i].Children = cloneChildren(cp.Models[i].Children)
	}
	return &cp
}

// mergeAppMCP takes the overlay's wholesale: it comes from the same push, and a field-by-field merge
// would keep an exposure the schema dropped.
func mergeAppMCP(base, overlay *RouteManifest) {
	if overlay.MCPApp != nil {
		base.MCPApp = cloneAppMCP(overlay.MCPApp)
	}
}

// Narrowed is a if extra adds nothing, else a copy with extra's switched-off operations added to
// a's own. It is a union and so can only remove what the schema declares: an entry for an operation
// or model the schema does not declare changes nothing a caller can reach, which is how an operation
// a later push drops simply disappears from the switch.
func (a *AppMCP) Narrowed(extra map[string]DisabledOps) *AppMCP {
	if a == nil || len(extra) == 0 {
		return a
	}
	cp := cloneAppMCP(a)
	if cp.DisabledOperations == nil {
		cp.DisabledOperations = make(map[string]DisabledOps, len(extra))
	}
	for model, add := range extra {
		cp.DisabledOperations[model] = unionDisabled(cp.DisabledOperations[model], add)
	}
	return cp
}

func unionDisabled(a, b DisabledOps) DisabledOps {
	if a.All || b.All {
		return DisabledOps{All: true}
	}
	ops := slices.Clone(a.Operations)
	for _, op := range b.Operations {
		if !slices.Contains(ops, op) {
			ops = append(ops, op)
		}
	}
	return DisabledOps{Operations: ops}
}

// cloneChildren is a copy of the relations with their own column and operation lists.
func cloneChildren(in []AppMCPChild) []AppMCPChild {
	out := slices.Clone(in)
	for i := range out {
		out[i].ForeignKey = slices.Clone(out[i].ForeignKey)
		out[i].References = slices.Clone(out[i].References)
		out[i].Ops = slices.Clone(out[i].Ops)
	}
	return out
}

// NamesRecordBy reports whether args name a record the way this model's key requires: a record_id
// for a model keyed on one field, and for one keyed on several a record_key holding exactly those
// fields, each a string or a number. Never both, never neither. A caller that sends the wrong form
// is refused, so a call that meant one record cannot be read by the database as another.
func (m AppMCPModel) NamesRecordBy(args map[string]json.RawMessage) bool {
	rawKey, byKey := args["record_key"]
	_, byID := args["record_id"]
	if byKey == byID {
		return false
	}
	if len(m.Key) <= 1 {
		return byID
	}
	return keyObjectNames(rawKey, m.Key)
}

// keyObjectNames reports whether raw is a key object (recordkey.Parse) holding exactly the columns.
func keyObjectNames(raw json.RawMessage, columns []string) bool {
	key, err := recordkey.Parse(raw)
	return err == nil && recordkey.Names(columns, key)
}

// AppMCPMaxArgsBytes is the most the arguments of one app MCP tool call may weigh: 1 MiB. The MCP
// refuses a call over it and the gateway holds the bodies it receives to it.
const AppMCPMaxArgsBytes = 1 << 20

// AppMCPFunctionAnswerHeader is how the gateway marks an answer to a tool call as the project's
// function's own. The gateway sets it itself and copies no header of the function's but the content
// type, so a function cannot set it and a refusal of the gateway's never carries it.
const AppMCPFunctionAnswerHeader = "X-Supatype-Mcp-Function-Answer"
