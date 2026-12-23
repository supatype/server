package proxy

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"sync"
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
	// Localized says the value is stored once per locale, { "<locale>": value }. Locales names them.
	Localized bool     `json:"localized,omitempty"`
	Locales   []string `json:"locales,omitempty"`
}

// adminShapeConfig is the part of the admin config the engine writes on every push that says what a
// field holds: per model its table, and per field the widget and the block types it allows.
type adminShapeConfig struct {
	Models       []adminShapeModel `json:"models"`
	Globals      []adminShapeModel `json:"globals"`
	Localization struct {
		Locales []string `json:"locales"`
	} `json:"localization"`
}

type adminShapeModel struct {
	TableName string            `json:"tableName"`
	Fields    []adminShapeField `json:"fields"`
}

type adminShapeField struct {
	Name      string `json:"name"`
	Widget    string `json:"widget"`
	Localized bool   `json:"localized"`
	Options   struct {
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

// fieldShape is what the admin config says one json field holds.
type fieldShape struct {
	kind      string
	blocks    []AppMCPBlock
	localized bool
}

// shapeIndex is the admin config read down to what the models answer needs: per table, per field name.
// The locales are the project's, named so an agent knows which keys a localised value takes.
type shapeIndex struct {
	locales []string
	tables  map[string]map[string]fieldShape
}

// blocks lists the block types a field allows, following nested fields down to maxShapeDepth.
func (ix *shapeIndex) blocks(f adminShapeField, depth int) []AppMCPBlock {
	if depth > maxShapeDepth {
		return nil
	}
	var out []AppMCPBlock
	for _, bt := range f.Options.BlockTypes {
		b := AppMCPBlock{Name: bt.Name}
		for _, nf := range bt.Fields {
			if k := nf.kind(); k != "" {
				b.Nested = append(b.Nested, ix.nested(nf, k, depth))
			}
		}
		out = append(out, b)
	}
	return out
}

func (ix *shapeIndex) nested(f adminShapeField, kind string, depth int) AppMCPNestedField {
	n := AppMCPNestedField{Name: f.Name, Kind: kind, Blocks: ix.blocks(f, depth+1), Localized: f.Localized}
	if f.Localized {
		n.Locales = ix.locales
	}
	return n
}

func newShapeIndex(body []byte) *shapeIndex {
	var cfg adminShapeConfig
	if len(body) == 0 || json.Unmarshal(body, &cfg) != nil {
		return nil
	}
	ix := &shapeIndex{locales: cfg.Localization.Locales, tables: map[string]map[string]fieldShape{}}
	for _, m := range slices.Concat(cfg.Models, cfg.Globals) {
		if _, seen := ix.tables[m.TableName]; !seen {
			ix.tables[m.TableName] = ix.fieldsOf(m)
		}
	}
	return ix
}

func (ix *shapeIndex) fieldsOf(m adminShapeModel) map[string]fieldShape {
	fields := map[string]fieldShape{}
	for _, af := range m.Fields {
		if k := af.kind(); k != "" {
			fields[af.Name] = fieldShape{kind: k, blocks: ix.blocks(af, 1), localized: af.Localized}
		}
	}
	return fields
}

// apply returns models with the shapes filled in. The input is not changed: its field slices belong to
// the live manifest. A table the config does not list is left as it was.
func (ix *shapeIndex) apply(models []AppMCPModel) []AppMCPModel {
	if ix == nil {
		return models
	}
	out := slices.Clone(models)
	for i, m := range out {
		if fields, ok := ix.tables[m.Table]; ok {
			out[i].Fields = ix.shapedFields(m.Fields, fields)
		}
	}
	return out
}

// shapedFields copies fields, filling in the shape of each json column the admin config calls rich text or blocks.
func (ix *shapeIndex) shapedFields(fields []AppMCPField, shapes map[string]fieldShape) []AppMCPField {
	out := slices.Clone(fields)
	for i, f := range out {
		if t := strings.ToLower(strings.TrimSpace(f.Type)); t != "json" && t != "jsonb" {
			continue
		}
		if s, ok := shapes[f.Name]; ok {
			out[i].Kind, out[i].Blocks, out[i].Localized = s.kind, s.blocks, s.localized
			if s.localized {
				out[i].Locales = ix.locales
			}
		}
	}
	return out
}

// WithFieldShapes returns models with the kind, allowed block names and localisation of each rich text
// and blocks field filled in from the stored admin config. An unreadable config, a table it does not
// list and a field it does not know leave the field as it was, so the agent gets today's description.
func WithFieldShapes(models []AppMCPModel, adminConfig []byte) []AppMCPModel {
	return newShapeIndex(adminConfig).apply(models)
}

// FieldShapeCache applies WithFieldShapes without reading the admin config again for every request: the
// config is parsed once and kept until its body changes, which it does only on a push.
type FieldShapeCache struct {
	mu     sync.Mutex
	loaded bool
	body   []byte
	idx    *shapeIndex
}

// Apply is WithFieldShapes using the cached reading of adminConfig.
func (c *FieldShapeCache) Apply(models []AppMCPModel, adminConfig []byte) []AppMCPModel {
	c.mu.Lock()
	if !c.loaded || !bytes.Equal(c.body, adminConfig) {
		c.loaded, c.body, c.idx = true, slices.Clone(adminConfig), newShapeIndex(adminConfig)
	}
	idx := c.idx
	c.mu.Unlock()
	return idx.apply(models)
}
