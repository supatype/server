package appmcp

import (
	"strings"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// schema is a JSON Schema object, built as a map so a tool's input is typed from the model's own
// fields at the time the tool list is built.
type schema = map[string]any

// jsonType maps a Postgres type name to the JSON Schema type its values take. A type that has no
// plain JSON form (json, jsonb, ranges, unknown) is described as any value.
func jsonType(pg string) string {
	pg = strings.ToLower(strings.TrimSpace(pg))
	if strings.HasSuffix(pg, "[]") || strings.HasPrefix(pg, "_") {
		return "array"
	}
	switch pg {
	case "smallint", "integer", "bigint", "int2", "int4", "int8", "serial", "bigserial":
		return "integer"
	case "numeric", "decimal", "real", "float4", "float8", "double precision", "money":
		return "number"
	case "boolean", "bool":
		return "boolean"
	case "json", "jsonb":
		return ""
	}
	return "string"
}

// fieldSchema is the schema of one field's value: its type, its allowed values and the
// developer's description.
func fieldSchema(f Field) schema {
	s := schema{}
	if t := jsonType(f.Type); t != "" {
		s["type"] = t
	}
	if len(f.Enum) > 0 {
		s["enum"] = f.Enum
	}
	if f.Description != nil && *f.Description != "" {
		s["description"] = *f.Description
	}
	return withShape(f, s)
}

func objectSchema(props schema, required []string) schema {
	s := schema{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// keyProps are the properties that address one record: the model's key columns.
func keyProps(m Model) (schema, []string) { return keyColumnProps(m, m.Key) }

// keyColumnProps is keyProps for the key columns cols of m.
func keyColumnProps(m Model, cols []string) (schema, []string) {
	props, required := schema{}, []string{}
	for _, name := range cols {
		s := schema{"type": "string", "description": "the record's key"}
		if f, ok := m.Field(name); ok {
			s = fieldSchema(f)
			if _, has := s["description"]; !has {
				s["description"] = "the record's key"
			}
		}
		props[name], required = s, append(required, name)
	}
	return props, required
}

func writeProps(fields []Field) (schema, []string) {
	props, required := schema{}, []string{}
	for _, f := range fields {
		props[f.Name] = fieldSchema(f)
		if f.Required {
			required = append(required, f.Name)
		}
	}
	return props, required
}

func listSchema(m Model) schema {
	filter := schema{}
	for _, f := range m.Fields {
		filter[f.Name] = schema{"type": "string", "description": filterHint(f)}
	}
	return objectSchema(schema{
		"filter": schema{
			"type": "object", "properties": filter, "additionalProperties": false,
			"description": "field to filter on, as <operator>.<value>. Filters are combined with AND",
		},
		"order": schema{"type": "string", "description": "a field name with an optional .asc or .desc"},
		"limit": schema{
			"type": "integer", "minimum": 1, "maximum": mcpserver.MaxListLimit, "description": "records to return, 1 to 100. Default 20",
		},
		"offset": schema{"type": "integer", "minimum": 0, "description": "records to skip, for paging"},
		"cursor": schema{"type": "string", "description": "nextCursor from the previous answer, to get the records after it. Not with offset. Valid for 15 minutes, with the same filter and order"},
	}, nil)
}

func getSchema(m Model) schema {
	props, required := keyProps(m)
	return objectSchema(props, required)
}

func createSchema(m Model) schema {
	props, required := writeProps(m.CreateFields())
	addNestedProps(m, props, OpCreate)
	return objectSchema(props, required)
}

// updateSchema is the key plus the writable fields, none of them required: an update changes only
// what it names, and needs at least one.
func updateSchema(m Model) schema {
	props, required := keyProps(m)
	fields, _ := writeProps(m.UpdateFields())
	for name, s := range fields {
		props[name] = s
	}
	addNestedProps(m, props, OpUpdate)
	return objectSchema(props, required)
}

// deleteSchema is the key, plus confirm unless the model turned the confirmation off.
func deleteSchema(m Model) schema {
	props, required := keyProps(m)
	if m.ConfirmDelete {
		props[confirmField] = confirmProperty
	}
	return objectSchema(props, required)
}

func publishSchema(m Model) schema {
	props, required := keyProps(m)
	props["locales"] = schema{
		"type": "array", "items": schema{"type": "string"}, "description": "the locales to publish. Default all",
	}
	return objectSchema(props, required)
}

var emptySchema = objectSchema(schema{}, nil)
