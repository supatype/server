package mcpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/supatype/server/internal/proxy"
)

// recordKey is how a data tool names the one record it works on, embedded in the tools' inputs the
// way modelRef and elevation are. A model keyed on one field takes id. A model keyed on several
// takes key, an object that names every one of them, so no request goes out with part of a key.
type recordKey struct {
	ID  string          `json:"id,omitempty" jsonschema:"the record's key, the value of the model's primaryKey column (see describe_model). For a model keyed on several fields (describe_model lists them as primaryKeys) pass key instead"`
	Key json.RawMessage `json:"key,omitempty"`
}

// recordKeyShapes is the schema of the key object, which the schema inferred from a json.RawMessage
// would describe as bytes.
var recordKeyShapes = shapes{"key": objectShape("for a model keyed on several fields only: an object of every key field to its value, such as {\"org\":\"acme\",\"seat\":3}. Values are strings or numbers")}

// composite says a record of the model is addressed by several fields.
func (m ModelDetail) composite() bool { return len(m.PrimaryKeys) > 1 }

// keyNames is the model's key columns as the messages name them.
func (m ModelDetail) keyNames() string {
	if m.composite() {
		return joinAnd(m.PrimaryKeys)
	}
	return m.PrimaryKey
}

// recordID is the id of a record of a model keyed on one field. It refuses a call that gave the key
// in the wrong form for the model: id on a composite model, key on a one-field model.
func recordID(m ModelDetail, k recordKey) (string, error) {
	switch {
	case m.composite() && k.ID != "":
		return "", fmt.Errorf("%s is keyed on %s: pass key, not id", m.Name, m.keyNames())
	case !m.composite() && len(k.Key) > 0:
		return "", fmt.Errorf("%s is keyed on %s: pass id, not key", m.Name, m.keyNames())
	case !m.composite() && strings.TrimSpace(k.ID) == "":
		return "", errors.New("id is required")
	}
	return k.ID, nil
}

// keyQuery selects one record by every one of its key columns.
func keyQuery(m ModelDetail, k recordKey) (url.Values, error) {
	id, err := recordID(m, k)
	if err != nil {
		return nil, err
	}
	if m.composite() {
		return compositeKeyQuery(m, k.Key)
	}
	return url.Values{m.PrimaryKey: {"eq." + id}}, nil
}

func compositeKeyQuery(m ModelDetail, key json.RawMessage) (url.Values, error) {
	values, err := compositeKeyValues(m, key)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	for col, v := range values {
		q.Set(col, "eq."+v)
	}
	return q, nil
}

// compositeKeyValues reads the key object of a model keyed on several fields: exactly its key
// fields, each a non-empty string or a number, as text.
func compositeKeyValues(m ModelDetail, key json.RawMessage) (map[string]string, error) {
	cols := m.PrimaryKeys
	var given map[string]json.RawMessage
	if json.Unmarshal(key, &given) != nil || len(given) != len(cols) {
		return nil, keyMustName(m, cols)
	}
	values := make(map[string]string, len(cols))
	for _, col := range cols {
		raw, ok := given[col]
		if !ok {
			return nil, keyMustName(m, cols)
		}
		v, ok := keyValue(raw)
		if !ok {
			return nil, fmt.Errorf("key field %q must be a non-empty string or a number", col)
		}
		values[col] = v
	}
	return values, nil
}

// recordRef is the record a drafts call names, as the functions take it: the one record_id of a model
// keyed on one field, or the record_key naming every key field of a model keyed on several. Embedded in
// a call's params, it adds exactly one of the two.
type recordRef struct {
	ID  string            `json:"record_id,omitempty"`
	Key map[string]string `json:"record_key,omitempty"`
}

// refOf is the record k names, refused when k gives the key in the wrong form for the model.
func refOf(m ModelDetail, k recordKey) (recordRef, error) {
	id, err := recordID(m, k)
	if err != nil {
		return recordRef{}, err
	}
	if !m.composite() {
		return recordRef{ID: id}, nil
	}
	values, err := compositeKeyValues(m, k.Key)
	return recordRef{Key: values}, err
}

// words names the record for a note: its id, or every key field with its value.
func (r recordRef) words(m ModelDetail) string {
	if r.Key == nil {
		return r.ID
	}
	parts := make([]string, len(m.PrimaryKeys))
	for i, col := range m.PrimaryKeys {
		parts[i] = col + "=" + r.Key[col]
	}
	return strings.Join(parts, ", ")
}

// snapshotQuery filters a model's snapshot table to the record: record_id, or record_<col> for every
// key column, so no read names fewer columns than the key has.
func (r recordRef) snapshotQuery() url.Values {
	if r.Key == nil {
		return url.Values{"record_id": {"eq." + r.ID}}
	}
	q := url.Values{}
	for col, v := range r.Key {
		q.Set("record_"+col, "eq."+v)
	}
	return q
}

func keyMustName(m ModelDetail, cols []string) error {
	return fmt.Errorf("key must name %s (the key of %s)", joinAnd(cols), m.Name)
}

// keyValue reads a key field's value, a non-empty string or a number, as the text of a filter.
func keyValue(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, strings.TrimSpace(s) != ""
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil && n != "" {
		return n.String(), true
	}
	return "", false
}

// joinAnd writes names as "a", "a and b" or "a, b and c".
func joinAnd(names []string) string {
	last := len(names) - 1
	if last == 0 {
		return names[0]
	}
	return strings.Join(names[:last], ", ") + " and " + names[last]
}

// with returns the shapes and one more property's.
func (s shapes) with(name string, shape *jsonschema.Schema) shapes {
	out := make(shapes, len(s)+1)
	maps.Copy(out, s)
	out[name] = shape
	return out
}

// declaredKey is the key the model was built with, as the manifest would record it: none when it
// names none, so the default applies.
func (m ModelDetail) declaredKey() proxy.ModelKey {
	if len(m.PrimaryKeys) > 0 {
		return m.PrimaryKeys
	}
	if m.PrimaryKey == "" {
		return nil
	}
	return proxy.ModelKey{m.PrimaryKey}
}

// withKey sets the model's key columns: one in PrimaryKey, which is how a model keyed on one field
// has always been described, or several in PrimaryKeys with PrimaryKey empty.
func (m ModelDetail) withKey(cols []string) ModelDetail {
	m.PrimaryKey, m.PrimaryKeys = "", nil
	if len(cols) == 1 {
		m.PrimaryKey = cols[0]
	} else {
		m.PrimaryKeys = cols
	}
	return m
}
