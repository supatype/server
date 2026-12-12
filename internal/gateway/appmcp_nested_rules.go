package gateway

import (
	"encoding/json"
	"slices"

	"github.com/supatype/server/internal/proxy"
)

// nestedRules is what differs between the two routes that run a nested call: how a table becomes a
// model, which operations a model allows, which fields a row may set and what the caller must hold.
// The reading, the checks and the plan are the same for both (appmcp_nested_call.go), so the app MCP's
// exposure, field lists and scopes stay behind this and nothing of them is in the shared code.
type nestedRules interface {
	// model is the model whose table is table in schema.
	model(schema, table string) (proxy.AppMCPModel, bool)
	// allows says whether op may be done to m at all.
	allows(m proxy.AppMCPModel, op string) bool
	// unwritable refuses a row that sets a field the caller may not.
	unwritable(m proxy.AppMCPModel, rows ...map[string]json.RawMessage) *appRefusal
	// mayWrite refuses a caller that may not write, nil when it may.
	mayWrite() *appRefusal
	// hasOne says whether a has-one relation may be written through this route.
	hasOne() bool
	// versionSettings says whether the body may carry version_bump, change_summary and expected_version.
	versionSettings() bool
}

// mcpRules are the app MCP's rules: the exposure the developer declared in mcp_app with the runtime
// switch laid over it, the fields it marks writable, and the token's scopes.
type mcpRules struct {
	app    *proxy.AppMCP
	scopes []string
}

func (m mcpRules) model(schema, table string) (proxy.AppMCPModel, bool) {
	return m.app.ModelForTable(schema, table)
}

func (m mcpRules) allows(model proxy.AppMCPModel, op string) bool { return m.app.Allows(model, op) }

func (m mcpRules) unwritable(model proxy.AppMCPModel, rows ...map[string]json.RawMessage) *appRefusal {
	return refuseUnwritable(model, rows...)
}

func (m mcpRules) mayWrite() *appRefusal { return requireWrite(m.scopes) }

// The app MCP offers lists only, and a version has no place in its tools: the CLI refuses a model that
// sets mcp.children beside a has-one child, and the route holds to the same.
func (mcpRules) hasOne() bool          { return false }
func (mcpRules) versionSettings() bool { return false }

// modelRules are the rules of an ordinary caller, read from the route manifest's models map. A model is
// open to whatever its own table's rules let the signed-in user do, as a REST write of it would be, so
// nothing is narrowed here: not the operations, not the fields (the catalog and the database refuse
// what a table does not have or the user may not write) and not a scope.
type modelRules struct {
	models map[string]proxy.ModelMeta
}

// nestedOps are the operations a relation may allow, so a model read from the models map allows them all
// and each relation's own ops decide.
var nestedOps = []string{opCreate, opUpdate, opDelete}

func (m modelRules) model(_, table string) (proxy.AppMCPModel, bool) {
	for _, name := range sortedKeys(m.models) {
		if meta := m.models[name]; meta.TableName(name) == table {
			return modelOf(name, meta), true
		}
	}
	return proxy.AppMCPModel{}, false
}

func (modelRules) allows(_ proxy.AppMCPModel, op string) bool { return slices.Contains(nestedOps, op) }

func (modelRules) unwritable(proxy.AppMCPModel, ...map[string]json.RawMessage) *appRefusal {
	return nil
}

func (modelRules) mayWrite() *appRefusal { return nil }

func (modelRules) hasOne() bool          { return true }
func (modelRules) versionSettings() bool { return true }

// modelOf is a models map entry as the shared nested code reads a model. It has no schema, so the table
// is in the profile schema of the request, as every model of the map is.
func modelOf(name string, meta proxy.ModelMeta) proxy.AppMCPModel {
	fields := make([]proxy.AppMCPField, len(meta.Fields))
	for i, f := range meta.Fields {
		fields[i] = proxy.AppMCPField{Name: f.Name, Type: f.Type, Readable: true, Writable: true, Required: f.Required}
	}
	return proxy.AppMCPModel{
		Model: name, Table: meta.TableName(name), Operations: nestedOps, Key: slices.Clone(meta.KeyColumns()),
		Fields: fields, Versions: meta.Versioned(), Drafts: meta.Drafts, Children: meta.Children,
	}
}
