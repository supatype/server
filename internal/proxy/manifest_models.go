package proxy

import "slices"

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

	// PrimaryKey is the key column. Empty means the default, "id": use KeyColumn.
	PrimaryKey string `json:"primaryKey,omitempty"`

	// Drafts says the model keeps drafts: versions without `drafts: false`. Editing it saves a draft
	// and the live row changes only on publish.
	Drafts bool `json:"drafts,omitempty"`

	// Fields are the model's columns in table order. No access rules and no defaults.
	Fields []ModelField `json:"fields,omitempty"`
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

// KeyColumn is the model's key column, or DefaultKeyColumn when the manifest records none.
func (m ModelMeta) KeyColumn() string {
	if m.PrimaryKey == "" {
		return DefaultKeyColumn
	}
	return m.PrimaryKey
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
