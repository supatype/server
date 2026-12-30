package appmcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/supatype/server/internal/proxy"
)

// toolArgs are a tool call's arguments, each still raw JSON.
type toolArgs map[string]json.RawMessage

// parseArgs reads the arguments object. No arguments at all is an empty object, and arguments over
// proxy.AppMCPMaxArgsBytes are refused.
func parseArgs(raw json.RawMessage) (toolArgs, error) {
	if len(raw) > proxy.AppMCPMaxArgsBytes {
		return nil, fmt.Errorf("the arguments are %d bytes, over the %d byte limit on one call, so nothing was done: send less in one call",
			len(raw), proxy.AppMCPMaxArgsBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return toolArgs{}, nil
	}
	var a toolArgs
	if err := json.Unmarshal(trimmed, &a); err != nil {
		return nil, errors.New("the arguments must be a JSON object")
	}
	return a, nil
}

// only refuses an argument that is not one of the names allowed, and says which are.
func (a toolArgs) only(allowed ...string) error {
	for name := range a {
		if !slices.Contains(allowed, name) {
			slices.Sort(allowed)
			return fmt.Errorf("unknown argument %q (arguments: %s)", name, strings.Join(allowed, ", "))
		}
	}
	return nil
}

// scalar reads an argument that is a string or a number, as the text it is filtered on.
func (a toolArgs) scalar(name string) (string, error) {
	raw, ok := a[name]
	if !ok {
		return "", fmt.Errorf("%s is required", name)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("%s is not valid JSON", name)
	}
	switch x := v.(type) {
	case string:
		if strings.TrimSpace(x) == "" {
			return "", fmt.Errorf("%s must not be empty", name)
		}
		return x, nil
	case float64:
		return strings.TrimSpace(string(raw)), nil
	}
	return "", fmt.Errorf("%s must be a string or a number", name)
}

// decode reads an optional argument into v, and says which one when it is the wrong type.
func (a toolArgs) decode(name string, v any) error {
	raw, ok := a[name]
	if !ok {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s has the wrong type: %v", name, shortTypeError(err))
	}
	return nil
}

func shortTypeError(err error) string {
	var ute *json.UnmarshalTypeError
	if errors.As(err, &ute) {
		return "expected " + ute.Type.String() + ", got " + ute.Value
	}
	return err.Error()
}

// keyValues reads the model's key from the arguments: one value per key column.
func keyValues(m Model, a toolArgs) (map[string]string, error) {
	if len(m.Key) == 0 {
		// A request with no key filter would touch every row the caller can see.
		return nil, fmt.Errorf("model %s has no key, so a single record cannot be addressed", m.Model)
	}
	out := make(map[string]string, len(m.Key))
	for _, col := range m.Key {
		v, err := a.scalar(col)
		if err != nil {
			return nil, err
		}
		out[col] = v
	}
	return out, nil
}

// keyQuery selects the one record the key names.
func keyQuery(m Model, key map[string]string) url.Values {
	q := url.Values{}
	for col, v := range key {
		q.Set(col, "eq."+v)
	}
	q.Set("select", m.Select())
	return q
}

// writeBody builds the body of a create or update from the arguments that are fields. Every one
// must be a writable field of the model with a value inside its enum, and a create must carry
// every required field. An update must change at least one. Nothing is passed on that was not
// checked against the model.
func writeBody(fields []Field, a toolArgs, create bool) ([]byte, error) {
	body, err := writeFields(fields, a, create)
	if err != nil {
		return nil, err
	}
	return encodeJSON(body)
}

// encodeJSON is json.Marshal without the escaping for HTML, which would make each < > and & of a
// value six bytes and push a call that is under the argument limit over the gateway's.
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// writeFields is writeBody's checked body before it is encoded, for a caller that adds to it.
func writeFields(fields []Field, a toolArgs, create bool) (map[string]json.RawMessage, error) {
	body := map[string]json.RawMessage{}
	byName := map[string]Field{}
	for _, f := range fields {
		byName[f.Name] = f
	}
	for name, raw := range a {
		f, ok := byName[name]
		if !ok {
			continue
		}
		if err := checkEnum(f, raw); err != nil {
			return nil, err
		}
		body[name] = raw
	}
	if create {
		if err := requireFields(fields, body); err != nil {
			return nil, err
		}
	} else if len(body) == 0 {
		return nil, fmt.Errorf("give at least one field to change (fields: %s)", fieldList(fields))
	}
	return body, nil
}

func requireFields(fields []Field, body map[string]json.RawMessage) error {
	var missing []string
	for _, f := range fields {
		if _, ok := body[f.Name]; f.Required && !ok {
			missing = append(missing, f.Name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required fields: %s", strings.Join(missing, ", "))
	}
	return nil
}

func fieldList(fields []Field) string {
	names := make([]string, 0, len(fields))
	for _, f := range fields {
		names = append(names, f.Name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// checkEnum refuses a value outside the field's allowed values. A field with no enum takes any.
func checkEnum(f Field, raw json.RawMessage) error {
	if len(f.Enum) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return fmt.Errorf("%s is not valid JSON", f.Name)
	}
	for _, allowed := range f.Enum {
		if reflect.DeepEqual(allowed, v) {
			return nil
		}
	}
	return fmt.Errorf("%s must be one of %v, got %s", f.Name, f.Enum, raw)
}

// unknownFields refuses an argument that is neither one of the fields given nor, when withKey, a key column, so a
// field the model does not expose is an error the agent can read, not silently dropped.
func unknownFields(m Model, a toolArgs, fields []Field, withKey bool, extra ...string) error {
	allowed := slices.Clone(extra)
	if withKey {
		allowed = append(allowed, m.Key...)
	}
	for _, f := range fields {
		allowed = append(allowed, f.Name)
	}
	return a.only(allowed...)
}

// without is the arguments minus the named ones.
func (a toolArgs) without(names ...string) toolArgs {
	out := make(toolArgs, len(a))
	for name, raw := range a {
		if !slices.Contains(names, name) {
			out[name] = raw
		}
	}
	return out
}

// encode is the arguments as the JSON object they came as.
func (a toolArgs) encode() ([]byte, error) {
	body, err := encodeJSON(map[string]json.RawMessage(a))
	if err != nil {
		return nil, fmt.Errorf("the arguments could not be encoded: %w", err)
	}
	return body, nil
}
