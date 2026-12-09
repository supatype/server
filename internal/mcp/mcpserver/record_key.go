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
	"github.com/supatype/server/internal/recordkey"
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
// fields, each a non-blank string or a number, as text.
func compositeKeyValues(m ModelDetail, key json.RawMessage) (map[string]string, error) {
	values, err := recordkey.Parse(key)
	var part *recordkey.PartError
	switch {
	case errors.As(err, &part):
		return nil, fmt.Errorf("key field %q must be a non-empty string or a number", part.Column)
	case err != nil || !recordkey.Names(m.PrimaryKeys, values):
		return nil, keyMustName(m, m.PrimaryKeys)
	}
	return values, nil
}

// refOf is the record k names, refused when k gives the key in the wrong form for the model.
func refOf(m ModelDetail, k recordKey) (recordkey.Ref, error) {
	id, err := recordID(m, k)
	if err != nil {
		return recordkey.Ref{}, err
	}
	if !m.composite() {
		return recordkey.Ref{ID: id}, nil
	}
	values, err := compositeKeyValues(m, k.Key)
	return recordkey.Ref{Key: values}, err
}

func keyMustName(m ModelDetail, cols []string) error {
	return fmt.Errorf("key must name %s (the key of %s)", joinAnd(cols), m.Name)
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
