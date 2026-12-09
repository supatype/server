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

// errDraftsCompositeKey is what a drafts tool answers for a model keyed on several fields: the
// drafts functions take one record_id, so they cannot address such a record yet.
var errDraftsCompositeKey = errors.New("drafts on a model keyed on several fields are not supported by this tool yet")

// composite says a record of the model is addressed by several fields.
func (m ModelDetail) composite() bool { return len(m.PrimaryKeys) > 1 }

// requireSingleKey refuses a model keyed on several fields, for the drafts tools that address a
// record by one key.
func requireSingleKey(m ModelDetail) error {
	if m.composite() {
		return fmt.Errorf("model %q: %w", m.Name, errDraftsCompositeKey)
	}
	return nil
}

// keyQuery selects one record by every one of its key columns.
func keyQuery(m ModelDetail, k recordKey) (url.Values, error) {
	if m.composite() {
		return compositeKeyQuery(m, k)
	}
	if len(k.Key) > 0 {
		return nil, fmt.Errorf("%s is keyed on %s: pass id, not key", m.Name, m.PrimaryKey)
	}
	if strings.TrimSpace(k.ID) == "" {
		return nil, errors.New("id is required")
	}
	return url.Values{m.PrimaryKey: {"eq." + k.ID}}, nil
}

func compositeKeyQuery(m ModelDetail, k recordKey) (url.Values, error) {
	cols := m.PrimaryKeys
	if k.ID != "" {
		return nil, fmt.Errorf("%s is keyed on %s: pass key, not id", m.Name, joinAnd(cols))
	}
	var given map[string]json.RawMessage
	if json.Unmarshal(k.Key, &given) != nil || len(given) != len(cols) {
		return nil, keyMustName(m, cols)
	}
	q := url.Values{}
	for _, col := range cols {
		raw, ok := given[col]
		if !ok {
			return nil, keyMustName(m, cols)
		}
		v, ok := keyValue(raw)
		if !ok {
			return nil, fmt.Errorf("key field %q must be a non-empty string or a number", col)
		}
		q.Set(col, "eq."+v)
	}
	return q, nil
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
