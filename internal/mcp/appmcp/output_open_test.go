package appmcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// resolvedSchema is s as a client that cached it would validate against it.
func resolvedSchema(t *testing.T, s schema) *jsonschema.Resolved {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var parsed jsonschema.Schema
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	resolved, err := parsed.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// Every output schema a client may have cached takes a row that has gained a column since, has lost
// one, or holds null where it held a value.
func TestOutputSchemasTakeARowThatChangedSinceTheyWereRead(t *testing.T) {
	m := Model{Model: "Task", UpsertKey: "ref", Fields: []Field{
		{Name: "ref", Type: "text", Readable: true, Writable: true},
		{Name: "points", Type: "int4", Readable: true, Writable: true},
		{Name: "body", Type: "jsonb", Readable: true, Writable: true, Kind: KindBlocks, Blocks: []Block{{Name: "quote"}}},
	}}
	rows := map[string]string{
		"a column added":    `{"ref":"a","points":1,"body":[],"added_since":"x"}`,
		"a column removed":  `{"ref":"a"}`,
		"a column now null": `{"ref":null,"points":null,"body":null}`,
		"a block key added": `{"ref":"a","body":[{"type":"quote","data":{},"added_since":1}]}`,
	}
	outputs := map[string]struct {
		schema schema
		answer string
	}{
		"get":  {getOutputSchema(m), `{"record":ROW,"added_since":1}`},
		"list": {listOutputSchema(m), `{"records":[ROW],"added_since":1}`},
		"bulk": {bulkOutputSchema(m), `{"results":[{"key":"a","outcome":"created","record":ROW,"added_since":1}]}`},
	}
	for tool, out := range outputs {
		resolved := resolvedSchema(t, out.schema)
		for change, row := range rows {
			var answer any
			if err := json.Unmarshal([]byte(strings.Replace(out.answer, "ROW", row, 1)), &answer); err != nil {
				t.Fatal(err)
			}
			if err := resolved.Validate(answer); err != nil {
				t.Errorf("%s with %s: %v", tool, change, err)
			}
		}
	}
}

// What a call may send stays closed: an argument the tool does not take is refused.
func TestInputSchemasStayClosed(t *testing.T) {
	m := modelNamed(t, "Task")
	for name, s := range map[string]schema{"list": listSchema(m), "create": createSchema(m), "update": updateSchema(m), "get": getSchema(m)} {
		if s["additionalProperties"] != false {
			t.Errorf("%s input schema takes unknown arguments", name)
		}
	}
}
