package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
)

// ModelField is one field of a model: its column, its kind in the schema, and whether it is required.
type ModelField struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Required bool   `json:"required,omitempty"`
}

// ModelMeta is what `supatype push` records about one model, for a reader that has no schema file:
// the project MCP service. See RouteManifest.Models.
type ModelMeta struct {
	// Label is the model's own Studio label, when its schema sets one.
	Label string `json:"label,omitempty"`

	// Versions says the model keeps versions (drafts and publishing).
	Versions bool `json:"versions,omitempty"`

	// Table is the model's Postgres table in the public schema. Empty in a manifest from before data
	// tools existed: use TableName.
	Table string `json:"table,omitempty"`

	// PrimaryKey is the key column, or every key column in declared order for a model keyed on
	// several. Empty means the default, "id": use KeyColumns.
	PrimaryKey ModelKey `json:"primaryKey,omitempty"`

	// Drafts says the model keeps drafts: versions without `drafts: false`. Editing it saves a draft
	// and the live row changes only on publish.
	Drafts bool `json:"drafts,omitempty"`

	// Fields are the model's columns in table order. No access rules and no defaults.
	Fields []ModelField `json:"fields,omitempty"`

	// Children are the relations a nested write (POST /nested/v1/{table}) may write through this model,
	// has-many lists and has-one details. mcp_app carries the has-many ones for a model that sets
	// mcp.children. Empty means none.
	Children []AppMCPChild `json:"children,omitempty"`

	// VersionsLabels is "semver" when each version carries a major, minor and patch label. Empty means
	// versions are plain integers.
	VersionsLabels string `json:"versions_labels,omitempty"`

	// VersionsInclude are the relation fields whose rows a version of this model holds with the parent's.
	VersionsInclude []string `json:"versions_include,omitempty"`
}

// Versioned says the model keeps versions of any kind: plain, labelled, or holding child rows.
func (m ModelMeta) Versioned() bool {
	return m.Versions || m.VersionsLabels != "" || len(m.VersionsInclude) > 0
}

// DefaultKeyColumn is the key column a model has when its schema names none.
const DefaultKeyColumn = "id"

// TableName is the model's table, or the model's own name when the manifest records none.
func (m ModelMeta) TableName(modelName string) string {
	if m.Table == "" {
		return modelName
	}
	return m.Table
}

// KeyColumns are the model's key columns in declared order, or DefaultKeyColumn alone when the
// manifest records none. More than one means a record is addressed by all of them. The slice is the
// manifest's own, shared with every reader of it: read it, never change it.
func (m ModelMeta) KeyColumns() []string {
	if len(m.PrimaryKey) == 0 {
		return []string{DefaultKeyColumn}
	}
	return m.PrimaryKey
}

// ModelKey is a model's key columns. A manifest writes one column as a string and several as an
// array, and ModelKey reads both and writes a single column back as the string it came as.
type ModelKey []string

var errModelKey = errors.New("a model's primaryKey must be a column name or an array of column names")

// UnmarshalJSON reads a column name or an array of column names.
func (k *ModelKey) UnmarshalJSON(raw []byte) error {
	raw = bytes.TrimSpace(raw)
	if bytes.Equal(raw, []byte("null")) {
		*k = nil
		return nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		*k = nil
		if one != "" {
			*k = ModelKey{one}
		}
		return nil
	}
	var many []string
	if json.Unmarshal(raw, &many) != nil {
		return errModelKey
	}
	*k = many
	return nil
}

// MarshalJSON writes one column as a string and several as an array.
func (k ModelKey) MarshalJSON() ([]byte, error) {
	if len(k) == 1 {
		return json.Marshal(k[0])
	}
	return json.Marshal([]string(k))
}

// Model returns what the manifest records about the model named name. Safe on a nil manifest.
func (m *RouteManifest) Model(name string) (ModelMeta, bool) {
	if m == nil {
		return ModelMeta{}, false
	}
	meta, ok := m.Models[name]
	return meta, ok
}

// cloneModels deep-copies the map for CloneRouteManifest, so one tenant's reload cannot change
// what another tenant's in-flight request is reading.
func cloneModels(models map[string]ModelMeta) map[string]ModelMeta {
	if len(models) == 0 {
		return nil
	}
	out := make(map[string]ModelMeta, len(models))
	for name, meta := range models {
		meta.Fields = slices.Clone(meta.Fields)
		meta.PrimaryKey = slices.Clone(meta.PrimaryKey)
		meta.Children = cloneChildren(meta.Children)
		meta.VersionsInclude = slices.Clone(meta.VersionsInclude)
		out[name] = meta
	}
	return out
}

// mergeModels takes the overlay's map wholesale, on the same terms as Tables: it comes from the same
// push, and a per-model merge would keep a dropped model alive.
func mergeModels(base, overlay *RouteManifest) {
	if overlay.Models != nil {
		base.Models = overlay.Models
	}
}
