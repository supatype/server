package mcpserver

import (
	"context"
	"errors"
	"sort"

	"github.com/supatype/server/internal/proxy"
)

// ErrModelNotFound is returned for a model the project does not have.
var ErrModelNotFound = errors.New("no such model")

// FieldSummary is one field of a model, as an agent needs it.
type FieldSummary struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
}

// ModelSummary is a model's name and what kind of content it holds.
type ModelSummary struct {
	Name     string `json:"name"`
	Label    string `json:"label,omitempty"`
	Versions bool   `json:"versions"`
	// Drafts says editing saves a draft and the live record changes only on
	// publish. Such a model has the draft and publishing tools.
	Drafts bool `json:"drafts"`
}

// ModelDetail is a model with its fields.
type ModelDetail struct {
	ModelSummary
	// Table is the Postgres table the data tools address.
	Table string `json:"table"`
	// PrimaryKey is the column a record is identified by, for a model keyed on one column. It is
	// empty for a model keyed on several: see PrimaryKeys.
	PrimaryKey string `json:"primaryKey"`
	// PrimaryKeys are the key columns in declared order, only for a model keyed on several columns.
	// A record of such a model is addressed by every one of them.
	PrimaryKeys []string       `json:"primaryKeys,omitempty"`
	Fields      []FieldSummary `json:"fields"`
}

// SchemaSource supplies the schema summary of the project a verified caller is
// in. It is asked only after the gateway has verified the caller, and reads as
// that caller.
type SchemaSource interface {
	Models(ctx context.Context, c Caller) ([]ModelSummary, error)
	Model(ctx context.Context, c Caller, name string) (ModelDetail, error)
}

// StaticSchemaSource is a fixed, in-memory SchemaSource for tests. The same
// models are returned for every caller.
type StaticSchemaSource []ModelDetail

// Models lists the models, ordered by name.
func (s StaticSchemaSource) Models(context.Context, Caller) ([]ModelSummary, error) {
	out := make([]ModelSummary, 0, len(s))
	for _, m := range s {
		out = append(out, m.ModelSummary)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Model returns one model, or ErrModelNotFound.
func (s StaticSchemaSource) Model(_ context.Context, _ Caller, name string) (ModelDetail, error) {
	for _, m := range s {
		if m.Name == name {
			meta := proxy.ModelMeta{Table: m.Table, PrimaryKey: m.declaredKey()}
			m.Table = meta.TableName(m.Name)
			return m.withKey(meta.KeyColumns()), nil
		}
	}
	return ModelDetail{}, ErrModelNotFound
}
