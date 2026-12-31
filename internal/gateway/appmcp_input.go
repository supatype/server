package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/supatype/server/internal/proxy"
)

// Input checking for a custom tool (Phase-15.6 phase 3, spec 7.1 step 4): a small subset of JSON
// Schema, which is all push writes. Types, required, enum, additionalProperties false, array items and
// the formats uuid, date and date-time. Nothing else in a schema is read, so nothing else is trusted.
const (
	// maxToolBody is the most a tool's arguments may weigh.
	maxToolBody = proxy.AppMCPMaxArgsBytes
	// maxToolDepth is how deep arguments may nest, whatever the schema says.
	maxToolDepth = 8
)

// toolSchema is a node of a tool's input schema.
type toolSchema struct {
	Type                 string                `json:"type"`
	Format               string                `json:"format"`
	Enum                 []json.RawMessage     `json:"enum"`
	Items                *toolSchema           `json:"items"`
	Properties           map[string]toolSchema `json:"properties"`
	Required             []string              `json:"required"`
	AdditionalProperties *bool                 `json:"additionalProperties"`
}

// inputError is why arguments were refused, and where.
type inputError struct {
	path    string
	message string
}

func (e *inputError) Error() string { return e.path + ": " + e.message }

func invalidAt(path, format string, args ...any) *inputError {
	return &inputError{path: path, message: fmt.Sprintf(format, args...)}
}

// parseToolSchema reads the schema a manifest carries for a tool.
func parseToolSchema(raw json.RawMessage) (toolSchema, error) {
	var s toolSchema
	if err := json.Unmarshal(raw, &s); err != nil {
		return toolSchema{}, err
	}
	return s, nil
}

// checkToolInput judges a body against the tool's schema. An empty body is the empty object. It returns
// the arguments as the top-level properties, still raw, for the caller to hand to what runs the tool.
func checkToolInput(body []byte, s toolSchema) (map[string]json.RawMessage, *inputError) {
	if len(body) > maxToolBody {
		return nil, invalidAt("", "the arguments are over %d bytes", maxToolBody)
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		body = []byte("{}")
	}
	if !json.Valid(body) {
		return nil, invalidAt("", "the arguments are not JSON")
	}
	if jsonDepth(body) > maxToolDepth {
		return nil, invalidAt("", "the arguments nest deeper than %d levels", maxToolDepth)
	}
	if err := checkNode(body, s, ""); err != nil {
		return nil, err
	}
	var props map[string]json.RawMessage
	if err := json.Unmarshal(body, &props); err != nil {
		return nil, invalidAt("", "the arguments must be an object")
	}
	return props, nil
}

// jsonDepth is how deeply valid JSON nests: a scalar is 0, an object or array adds one.
func jsonDepth(b []byte) int {
	depth, deepest, inString, escaped := 0, 0, false, false
	for _, c := range b {
		switch {
		case inString && escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
		case inString:
		case c == '{' || c == '[':
			depth++
			deepest = max(deepest, depth)
		case c == '}' || c == ']':
			depth--
		}
	}
	return deepest
}

// kindOf is the JSON type of a value, from its first byte. Valid JSON has been checked already.
func kindOf(raw json.RawMessage) string {
	switch raw[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	}
	return "number"
}

func checkNode(raw json.RawMessage, s toolSchema, path string) *inputError {
	raw = bytes.TrimSpace(raw)
	kind := kindOf(raw)
	if err := checkType(raw, kind, s.Type, path); err != nil {
		return err
	}
	if len(s.Enum) > 0 && !inEnum(raw, s.Enum) {
		return invalidAt(path, "is not one of the allowed values")
	}
	switch kind {
	case "object":
		return checkObject(raw, s, path)
	case "array":
		return checkArray(raw, s, path)
	case "string":
		return checkFormat(raw, s.Format, path)
	}
	return nil
}

func checkType(raw json.RawMessage, kind, want, path string) *inputError {
	switch {
	case want == "":
		return nil
	case want == "integer" && kind == "number":
		if !isWholeNumber(raw) {
			return invalidAt(path, "must be a whole number")
		}
		return nil
	case want == "number" && kind == "number", want == kind:
		return nil
	}
	return invalidAt(path, "must be %s, got %s", want, kind)
}

// isWholeNumber is true for 3 and 3.0 and false for 1.5. Anything past 2^53 is not exact in a double,
// so it must be written without a fraction to count.
func isWholeNumber(raw json.RawMessage) bool {
	if _, err := strconv.ParseInt(string(raw), 10, 64); err == nil {
		return true
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	return err == nil && !math.IsInf(f, 0) && f == math.Trunc(f) && math.Abs(f) < 1<<53
}

func inEnum(raw json.RawMessage, enum []json.RawMessage) bool {
	got := compactJSON(raw)
	return slices.ContainsFunc(enum, func(e json.RawMessage) bool { return bytes.Equal(compactJSON(e), got) })
}

func compactJSON(raw json.RawMessage) []byte {
	var buf bytes.Buffer
	_ = json.Compact(&buf, raw) // raw is valid JSON: checkToolInput has judged the whole body
	return buf.Bytes()
}

func checkObject(raw json.RawMessage, s toolSchema, path string) *inputError {
	var props map[string]json.RawMessage
	_ = json.Unmarshal(raw, &props) // kind is object and the body is valid JSON
	for _, name := range s.Required {
		if _, ok := props[name]; !ok {
			return invalidAt(joinPath(path, name), "is required")
		}
	}
	for _, name := range sortedNames(props) {
		sub, declared := s.Properties[name]
		if !declared {
			if s.AdditionalProperties == nil || !*s.AdditionalProperties {
				return invalidAt(joinPath(path, name), "is not an argument of this tool")
			}
			continue
		}
		if err := checkNode(props[name], sub, joinPath(path, name)); err != nil {
			return err
		}
	}
	return nil
}

func checkArray(raw json.RawMessage, s toolSchema, path string) *inputError {
	if s.Items == nil {
		return nil
	}
	// The items are read one at a time: a list of all of them takes many times the memory of the text. Kind
	// is array and the body is valid JSON, so no read fails.
	items := json.NewDecoder(bytes.NewReader(raw))
	_, _ = items.Token()
	var item json.RawMessage
	for i := 0; items.More(); i++ {
		_ = items.Decode(&item)
		if err := checkNode(item, *s.Items, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

var uuidShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func checkFormat(raw json.RawMessage, format, path string) *inputError {
	var text string
	_ = json.Unmarshal(raw, &text) // kind is string and the body is valid JSON
	switch format {
	case "uuid":
		if !uuidShape.MatchString(text) {
			return invalidAt(path, "must be a uuid")
		}
	case "date":
		if _, err := time.Parse(time.DateOnly, text); err != nil {
			return invalidAt(path, "must be a date such as 2026-12-01")
		}
	case "date-time":
		if _, err := time.Parse(time.RFC3339, text); err != nil {
			return invalidAt(path, "must be a date and time such as 2026-12-01T09:00:00Z")
		}
	}
	return nil
}

// joinPath extends a path. The root is the empty path; a property is its name.
func joinPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

func sortedNames(m map[string]json.RawMessage) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}
