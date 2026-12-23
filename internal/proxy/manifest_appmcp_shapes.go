package proxy

import (
	"encoding/json"
	"slices"
	"strings"
)

// The kinds of a field whose stored value has a shape of its own.
const (
	FieldKindRichText = "richText"
	FieldKindBlocks   = "blocks"
)

// maxShapeDepth is how many levels of blocks a field description follows. The schema refuses more
// than three, so a deeper config is not one this server wrote and is not followed.
const maxShapeDepth = 3

// AppMCPBlock is one block type a rich text or blocks field allows. Nested lists the fields of the
// block that are themselves rich text or blocks, so an agent knows the names allowed one level down.
type AppMCPBlock struct {
	Name   string              `json:"name"`
	Nested []AppMCPNestedField `json:"nested,omitempty"`
}

// AppMCPNestedField is a rich text or blocks field inside a block.
type AppMCPNestedField struct {
	Name   string        `json:"name"`
	Kind   string        `json:"kind"`
	Blocks []AppMCPBlock `json:"blocks,omitempty"`
}

// adminShapeConfig is the part of the admin config the engine writes on every push that says what a
// field holds: per model its table, and per field the widget and the block types it allows.
type adminShapeConfig struct {
	Models  []adminShapeModel `json:"models"`
	Globals []adminShapeModel `json:"globals"`
}

type adminShapeModel struct {
	TableName string            `json:"tableName"`
	Fields    []adminShapeField `json:"fields"`
}

type adminShapeField struct {
	Name    string `json:"name"`
	Widget  string `json:"widget"`
	Options struct {
		BlockTypes []adminBlockType `json:"blockTypes"`
	} `json:"options"`
}

type adminBlockType struct {
	Name   string            `json:"name"`
	Fields []adminShapeField `json:"fields"`
}

// kind is the field's shape kind, or empty for a field that holds an ordinary value.
func (f adminShapeField) kind() string {
	switch f.Widget {
	case "richtext":
		return FieldKindRichText
	case "blocks":
		return FieldKindBlocks
	}
	return ""
}

func (f adminShapeField) blocks(depth int) []AppMCPBlock {
	if depth > maxShapeDepth {
		return nil
	}
	var out []AppMCPBlock
	for _, bt := range f.Options.BlockTypes {
		b := AppMCPBlock{Name: bt.Name}
		for _, nf := range bt.Fields {
			if k := nf.kind(); k != "" {
				b.Nested = append(b.Nested, AppMCPNestedField{Name: nf.Name, Kind: k, Blocks: nf.blocks(depth + 1)})
			}
		}
		out = append(out, b)
	}
	return out
}

// WithFieldShapes returns models with the kind and allowed block names of each rich text and blocks
// field filled in from the stored admin config. The input is not changed: its field slices belong to
// the live manifest. An unreadable config, a table it does not list and a field it does not know
// leave the field as it was, so the agent gets today's description.
func WithFieldShapes(models []AppMCPModel, adminConfig []byte) []AppMCPModel {
	var cfg adminShapeConfig
	if len(adminConfig) == 0 || json.Unmarshal(adminConfig, &cfg) != nil {
		return models
	}
	out := slices.Clone(models)
	for i, m := range out {
		admin, ok := cfg.table(m.Table)
		if !ok {
			continue
		}
		out[i].Fields = shapedFields(m.Fields, admin)
	}
	return out
}

func (c adminShapeConfig) table(name string) (adminShapeModel, bool) {
	for _, m := range slices.Concat(c.Models, c.Globals) {
		if m.TableName == name {
			return m, true
		}
	}
	return adminShapeModel{}, false
}

// shapedFields copies fields, filling in the kind of each json column the admin config calls rich text or blocks.
func shapedFields(fields []AppMCPField, admin adminShapeModel) []AppMCPField {
	out := slices.Clone(fields)
	for i, f := range out {
		if t := strings.ToLower(strings.TrimSpace(f.Type)); t != "json" && t != "jsonb" {
			continue
		}
		for _, af := range admin.Fields {
			if af.Name == f.Name && af.kind() != "" {
				out[i].Kind, out[i].Blocks = af.kind(), af.blocks(1)
			}
		}
	}
	return out
}
