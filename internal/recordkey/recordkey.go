// Package recordkey is the one reader of how a call names a record on a model with drafts: by id, for
// a model keyed on one field, or by a key object holding every key field, for a model keyed on several.
//
// The gateway, the hook middleware, the preview API and both MCP servers all read the same request, so
// they must agree on what a key object is. A reader stricter in one place than another is a way past
// the stricter one. This package imports nothing from this repository.
package recordkey

import (
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
)

var (
	// ErrNotObject means the key was not a JSON object.
	ErrNotObject = errors.New("the key is not a JSON object")
	// ErrEmpty means the key object named no field.
	ErrEmpty = errors.New("the key object is empty")
	// ErrBoth and ErrNeither mean a call named its record twice, or not at all.
	ErrBoth    = errors.New("the record is named by both an id and a key")
	ErrNeither = errors.New("the record is named by neither an id nor a key")
)

// PartError means one field of the key object was not a non-blank string or a number.
type PartError struct{ Column string }

func (e *PartError) Error() string { return "key field " + e.Column + " is not a string or a number" }

// Parse reads a key object: a non-empty JSON object whose values are non-blank strings or numbers,
// each as text. Numbers keep the text they were written with. Booleans, null, lists, objects and
// blank strings are refused.
func Parse(raw json.RawMessage) (map[string]string, error) {
	var parts map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil || parts == nil {
		return nil, ErrNotObject
	}
	if len(parts) == 0 {
		return nil, ErrEmpty
	}
	columns := make([]string, 0, len(parts))
	for column := range parts {
		columns = append(columns, column)
	}
	slices.Sort(columns)
	key := make(map[string]string, len(parts))
	for _, column := range columns {
		text, ok := partText(parts[column])
		if !ok {
			return nil, &PartError{Column: column}
		}
		key[column] = text
	}
	return key, nil
}

// partText is a non-blank JSON string, or a JSON number as written, as text. The first byte decides:
// json.Unmarshal would read null into a string as "" and a quoted number into a number.
func partText(raw json.RawMessage) (string, bool) {
	switch {
	case raw[0] == '"':
		var s string
		ok := json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != ""
		return s, ok
	case raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9'):
		var n json.Number
		ok := json.Unmarshal(raw, &n) == nil
		return n.String(), ok
	}
	return "", false
}

// Choose checks that a call names its record exactly one way.
func Choose(hasID, hasKey bool) error {
	switch {
	case hasID && hasKey:
		return ErrBoth
	case !hasID && !hasKey:
		return ErrNeither
	}
	return nil
}

// Names reports whether key holds exactly the given columns.
func Names(columns []string, key map[string]string) bool {
	if len(columns) == 0 || len(columns) != len(key) {
		return false
	}
	for _, column := range columns {
		if _, ok := key[column]; !ok {
			return false
		}
	}
	return true
}

// Ref is the record a call names: ID for a model keyed on one field, Key (by key column) for one keyed
// on several. Embedded in a call's params it adds exactly one of record_id and record_key.
type Ref struct {
	ID  string            `json:"record_id,omitempty"`
	Key map[string]string `json:"record_key,omitempty"`
}

// Words names the record for a note: its id, or each of columns with its value, in that order.
func (r Ref) Words(columns []string) string {
	if r.Key == nil {
		return r.ID
	}
	parts := make([]string, len(columns))
	for i, column := range columns {
		parts[i] = column + "=" + r.Key[column]
	}
	return strings.Join(parts, ", ")
}

// SnapshotQuery filters a model's snapshot table to the record: record_id, or record_<column> for
// every key column. A key with no column gives an empty filter, which callers must not send.
func (r Ref) SnapshotQuery() url.Values {
	if r.Key == nil {
		return url.Values{"record_id": {"eq." + r.ID}}
	}
	q := url.Values{}
	for column, value := range r.Key {
		q.Set("record_"+column, "eq."+value)
	}
	return q
}
