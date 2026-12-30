package appmcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// maxOutputBytes is the most JSON one tool answer may hold (contract section 8.2). It is a server
// constant for the generated tools; a custom tool carries its own max_output_bytes (custom.go).
const maxOutputBytes = 131072

// overCapMessage is what a tool other than _list says when its answer does not fit.
func overCapMessage(size int) string {
	return fmt.Sprintf("the answer is %d bytes, over the %d byte cap on one answer", size, maxOutputBytes)
}

// truncatedNote is what a _list answer says when records were dropped to fit the cap.
var truncatedNote = fmt.Sprintf(
	"Answer cut to fit %d bytes. Lower limit, narrow the filter, or page with nextCursor.", maxOutputBytes)

// rowSchema is one record: a property per exposed field, typed by fieldSchema so the developer's
// describe text shows. A value can be null (a nullable column, or a field with a read rule), so
// every typed property allows null. Nothing is required, other properties are allowed and no
// values are listed: a client keeps this schema, and a column or a value added since it was read
// must not fail an answer.
func rowSchema(m Model) schema {
	props := schema{}
	for _, f := range m.Fields {
		s := fieldSchema(f)
		describeValues(s, f.Enum)
		if t, ok := s["type"].(string); ok {
			s["type"] = []string{t, "null"}
		}
		openSchema(s)
		props[f.Name] = s
	}
	return schema{"type": "object", "properties": props}
}

// maxKnownValues is the most bytes of values a description is given.
const maxKnownValues = 200

// describeValues adds the values known now to the description, unless it says them all already or
// the list of them is long.
func describeValues(s schema, values []any) {
	desc, _ := s["description"].(string)
	names := make([]string, len(values))
	said := true
	for i, v := range values {
		names[i] = valueText(v)
		said = said && strings.Contains(desc, names[i])
	}
	list := strings.Join(names, ", ")
	if said || len(list) > maxKnownValues {
		return
	}
	if desc != "" {
		desc = strings.TrimSuffix(desc, ".") + ". "
	}
	s["description"] = desc + "Known values: " + list
}

// valueText is an allowed value as a description says it: a number in full, never with an exponent.
func valueText(v any) string {
	if n, ok := v.(float64); ok {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

// openSchema takes out of an output schema node what would fail an answer once the project's schema
// has moved on: closed objects and lists of allowed values, at any depth, as inside the value of a
// rich text or blocks field.
func openSchema(node any) {
	switch n := node.(type) {
	case map[string]any:
		if n["additionalProperties"] == false {
			delete(n, "additionalProperties")
		}
		// The keyword is a list. A property that happens to be called enum is a map, and stays.
		if _, ok := n["enum"].([]any); ok {
			delete(n, "enum")
		}
		for _, child := range n {
			openSchema(child)
		}
	case []any:
		for _, child := range n {
			openSchema(child)
		}
	}
}

func getOutputSchema(m Model) schema {
	return schema{
		"type": "object", "required": []string{"record"},
		"properties": schema{"record": rowSchema(m)},
	}
}

func listOutputSchema(m Model) schema {
	return schema{
		"type": "object", "required": []string{"records"},
		"properties": schema{
			"records":    schema{"type": "array", "items": rowSchema(m)},
			"count":      schema{"type": "integer", "description": "records matching the filter, ignoring limit and offset"},
			"nextCursor": schema{"type": []string{"string", "null"}, "description": "pass as cursor for the next page, null when there is no more or the list cannot be continued with a cursor. Absent when the call used offset"},
			"order":      schema{"type": "string", "description": "the order used, given when the call named none"},
			"truncated":  schema{"type": "boolean", "description": "true when records were left off to fit the size cap"},
			"note":       schema{"type": "string", "description": "present when the answer was cut or cannot be continued with a cursor"},
		},
	}
}

// fitRecords drops whole records from the end of a _list answer until it fits maxOutputBytes. It
// sets truncated and the note when it dropped any. The records are compacted once and their sizes
// summed, so each step costs one encode of the envelope, not of every record.
func fitRecords(out map[string]any, records []json.RawMessage) error {
	if records == nil {
		records = []json.RawMessage{}
	}
	sizes := make([]int, len(records))
	total := 0
	for i, rec := range records {
		var buf bytes.Buffer
		if err := json.Compact(&buf, rec); err != nil {
			return fmt.Errorf("the gateway's answer was not JSON: %w", err)
		}
		records[i], sizes[i] = buf.Bytes(), buf.Len()
		total += sizes[i]
	}
	out["records"] = records
	if envelopeSize(out, len(records), total) <= maxOutputBytes {
		return nil
	}
	out["truncated"], out["note"] = true, truncatedNote
	n := len(records)
	for n > 0 && envelopeSize(out, n, total) > maxOutputBytes {
		n--
		total -= sizes[n]
	}
	out["records"] = records[:n]
	return nil
}

// envelopeSize is the encoded size of out with n records of the given summed size in place of its
// records. Everything in out is a number, a string, a bool, nil or a record already checked as
// JSON, so it always encodes.
func envelopeSize(out map[string]any, n, recordBytes int) int {
	saved := out["records"]
	out["records"] = []json.RawMessage{}
	empty, _ := json.Marshal(out)
	out["records"] = saved
	if n == 0 {
		return len(empty)
	}
	return len(empty) + recordBytes + n - 1
}

// fieldHints lists the model's exposed fields, each followed by its describe text in brackets when
// it has one. A field outside the exposed set is never named.
func fieldHints(m Model) string {
	parts := make([]string, 0, len(m.Fields))
	for _, f := range m.Fields {
		if f.Description != nil && *f.Description != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", f.Name, *f.Description))
		} else {
			parts = append(parts, f.Name)
		}
	}
	return strings.Join(parts, ", ")
}

func unknownFieldError(m Model, name string) error {
	return fmt.Errorf("unknown field %q on %s. Fields: %s", name, m.Model, fieldHints(m))
}

// checkListFields refuses a filter or order field that is not an exposed field, naming the fields
// with their hints. A malformed order direction is left to the query builder to explain.
func checkListFields(m Model, in listArgs) error {
	names := make([]string, 0, len(in.filter))
	for name := range in.filter {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if _, ok := m.Field(name); !ok {
			return unknownFieldError(m, name)
		}
	}
	field := in.order
	if i := strings.LastIndexByte(field, '.'); i >= 0 {
		if dir := field[i+1:]; dir != "asc" && dir != "desc" {
			return nil
		}
		field = field[:i]
	}
	if field == "" {
		return nil
	}
	if _, ok := m.Field(field); !ok {
		return unknownFieldError(m, field)
	}
	return nil
}

// filterDescription describes the filter object, once for every field in it: how a condition is
// written and which operators there are.
func filterDescription() string {
	return "Each property filters that field, written <operator>.<value>, for example eq.value or in.(a,b). Operators: " +
		strings.Join(mcpserver.FilterOperators(), ", ") + ". Filters are combined with AND"
}

// filterProperty is one field of the filter. It says only what is the field's own, its describe text.
func filterProperty(f Field) schema {
	s := schema{"type": "string"}
	if f.Description != nil && *f.Description != "" {
		s["description"] = *f.Description
	}
	return s
}

// recordBytes is the summed size of records already compacted.
func recordBytes(records []json.RawMessage) int {
	total := 0
	for _, r := range records {
		total += len(r)
	}
	return total
}

// addNote adds a sentence to the answer's note, after what is there, once.
func addNote(out map[string]any, sentence string) {
	prev, _ := out["note"].(string)
	switch {
	case prev == "":
		out["note"] = sentence
	case !strings.Contains(prev, sentence):
		out["note"] = prev + " " + sentence
	}
}

// cutText is body held to max bytes at a rune boundary, then the label that says it was cut. It is
// what a custom tool answers when its answer is over the tool's own max_output_bytes.
func cutText(body []byte, max int) string {
	end := min(len(body), max)
	for end > 0 && end < len(body) && !utf8.RuneStart(body[end]) {
		end--
	}
	return fmt.Sprintf("%s\n[cut at %d bytes: max_output_bytes]", body[:end], max)
}
