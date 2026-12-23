package appmcp

import "strings"

// shapeSchema describes a rich text or blocks field's value the way the database CHECK reads it, so
// an agent writes a document the column accepts. It returns nil for any other field.
func shapeSchema(f Field) schema {
	switch f.Kind {
	case KindRichText:
		return richTextSchema(f.Blocks)
	case KindBlocks:
		return blocksSchema(f.Blocks)
	}
	return nil
}

// withShape lays the field's shape under the developer's description, which stays first.
func withShape(f Field, s schema) schema {
	shape := shapeSchema(f)
	if shape == nil {
		return s
	}
	dev, _ := s["description"].(string)
	note, _ := shape["description"].(string)
	for k, v := range shape {
		s[k] = v
	}
	if dev != "" {
		s["description"] = dev + ". " + note
	}
	return s
}

func namesOf(blocks []Block) []string {
	names := make([]string, 0, len(blocks))
	for _, b := range blocks {
		names = append(names, b.Name)
	}
	return names
}

func blockNames(blocks []Block) []any {
	names := make([]any, 0, len(blocks))
	for _, b := range blocks {
		names = append(names, b.Name)
	}
	return names
}

// blockEntry is one block: its type, one of the allowed names, and its data. A block that holds rich
// text or blocks fields of its own says which names those allow.
func blockEntry(blocks []Block) schema {
	name := schema{"type": "string"}
	if len(blocks) > 0 {
		name["enum"] = blockNames(blocks)
	}
	s := objectSchema(schema{
		"type": name,
		"data": schema{"type": "object", "description": "the block's field values, by field name"},
	}, []string{"type", "data"})
	var nested []any
	for _, b := range blocks {
		if len(b.Nested) > 0 {
			nested = append(nested, nestedRule(b))
		}
	}
	if len(nested) > 0 {
		s["allOf"] = nested
	}
	return s
}

// nestedRule says that for a block of this type, its nested fields take these shapes.
func nestedRule(b Block) schema {
	props := schema{}
	for _, n := range b.Nested {
		props[n.Name] = shapeSchema(Field{Kind: n.Kind, Blocks: n.Blocks})
	}
	return schema{
		"if":   schema{"properties": schema{"type": schema{"const": b.Name}}},
		"then": schema{"properties": schema{"data": schema{"type": "object", "properties": props}}},
	}
}

func blocksSchema(blocks []Block) schema {
	return schema{
		"type":  "array",
		"items": blockEntry(blocks),
		"description": "an array of blocks, each { \"type\": \"<block name>\", \"data\": { ... } }. Block names: " +
			joinNames(namesOf(blocks)) + nestedNote(blocks),
	}
}

func richTextSchema(blocks []Block) schema {
	item := schema{"type": "object", "description": "a Lexical node, such as a paragraph, heading or list"}
	note := "a Lexical document { \"root\": { \"type\": \"root\", \"children\": [ ... ] } }."
	if len(blocks) > 0 {
		item = schema{"anyOf": []any{supatypeBlockNode(blocks), item}}
		note += " A block is a direct child of root shaped { \"type\": \"supatype-block\", \"version\": 1, " +
			"\"block\": { \"type\": \"<block name>\", \"data\": { ... } } }. Block names: " + joinNames(namesOf(blocks)) + nestedNote(blocks)
	}
	root := objectSchema(schema{
		"type":     schema{"type": "string", "enum": []any{"root"}},
		"children": schema{"type": "array", "items": item},
	}, []string{"type", "children"})
	root["additionalProperties"] = true
	doc := objectSchema(schema{"root": root}, []string{"root"})
	doc["additionalProperties"] = true
	doc["description"] = note
	return doc
}

func supatypeBlockNode(blocks []Block) schema {
	return objectSchema(schema{
		"type":    schema{"type": "string", "enum": []any{"supatype-block"}},
		"version": schema{"type": "integer", "enum": []any{1}},
		"block":   blockEntry(blocks),
	}, []string{"type", "version", "block"})
}

// nestedNote names the nested fields of each block and the block names each allows.
func nestedNote(blocks []Block) string {
	var parts []string
	for _, b := range blocks {
		for _, n := range b.Nested {
			parts = append(parts, "in a "+b.Name+" block, data."+n.Name+" is a "+n.Kind+" field allowing: "+joinNames(namesOf(n.Blocks))+nestedNote(n.Blocks))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return ". " + strings.Join(parts, "; ")
}
