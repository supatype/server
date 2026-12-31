package appmcp

import (
	"encoding/json"
	"strconv"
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
		{Name: "text", Type: "jsonb", Readable: true, Writable: true, Kind: KindRichText, Blocks: []Block{{Name: "quote"}}},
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

// An enum or a block type may gain a value after a client read the schema, so no output schema
// lists them. The description says which are known, and what a call may send stays listed.
func TestOutputSchemasTakeANewAllowedValue(t *testing.T) {
	told := "open or done"
	m := Model{Model: "Task", Fields: []Field{
		{Name: "status", Type: "text", Readable: true, Writable: true, Enum: []any{"open", "done"}, Description: &told},
		{Name: "size", Type: "text", Readable: true, Writable: true, Enum: []any{"small", "large"}},
		{Name: "body", Type: "jsonb", Readable: true, Writable: true, Kind: KindBlocks, Blocks: []Block{{Name: "quote"}}},
		{Name: "text", Type: "jsonb", Readable: true, Writable: true, Kind: KindRichText, Blocks: []Block{{Name: "quote"}}},
	}}
	row := json.RawMessage(`{"status":"parked","size":"huge","body":[{"type":"table","data":{}}]}`)
	var answer any
	if err := json.Unmarshal([]byte(`{"record":`+string(row)+`}`), &answer); err != nil {
		t.Fatal(err)
	}
	if err := resolvedSchema(t, getOutputSchema(m)).Validate(answer); err != nil {
		t.Errorf("a new value fails the answer: %v", err)
	}
	props := rowSchema(m)["properties"].(schema)
	if got := props["status"].(schema)["description"]; got != told {
		t.Errorf("values already said are said again: %q", got)
	}
	if got := props["size"].(schema)["description"]; got != "Known values: small, large" {
		t.Errorf("size description = %q", got)
	}
	in := createSchema(m)["properties"].(schema)["size"].(schema)
	if len(in["enum"].([]any)) != 2 {
		t.Errorf("the input schema lost its enum: %v", in)
	}
}

// A long list of values is left out of the description.
func TestALongListOfValuesIsNotPutInTheDescription(t *testing.T) {
	values := make([]any, 60)
	for i := range values {
		values[i] = "value_" + strconv.Itoa(i)
	}
	props := rowSchema(Model{Fields: []Field{{Name: "code", Type: "text", Enum: values}}})["properties"].(schema)
	if got, has := props["code"].(schema)["description"]; has {
		t.Errorf("description = %q", got)
	}
}

// Numbers are written out in full, as a client writes them, and never with an exponent.
func TestKnownNumberValuesAreWrittenInFull(t *testing.T) {
	s := schema{}
	describeValues(s, []any{float64(1000000), 2.5, true})
	if got := s["description"]; got != "Known values: 1000000, 2.5, true" {
		t.Errorf("description = %q", got)
	}
}
