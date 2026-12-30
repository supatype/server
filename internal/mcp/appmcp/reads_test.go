package appmcp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func outputSchemaOf(t *testing.T, tool *sdk.Tool) map[string]any {
	t.Helper()
	raw, err := json.Marshal(tool.OutputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("output schema %s: %v", raw, err)
	}
	return m
}

func TestReadToolsDeclareAnOutputSchemaWithTheFieldHints(t *testing.T) {
	r := newRig(t, nil)
	tools := toolNames(t, r.connect(t, token(t, "u1", nil)))

	get := outputSchemaOf(t, tools["task_get"])["properties"].(map[string]any)["record"].(map[string]any)["properties"].(map[string]any)
	if get["title"].(map[string]any)["description"] != "What needs doing" {
		t.Errorf("get record title = %v", get["title"])
	}
	if got := get["status"].(map[string]any)["enum"].([]any); len(got) != 4 || got[3] != nil {
		t.Errorf("get record status enum = %v", got)
	}
	list := outputSchemaOf(t, tools["task_list"])
	props := list["properties"].(map[string]any)
	items := props["records"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	if items["title"].(map[string]any)["description"] != "What needs doing" {
		t.Errorf("list row title = %v", items["title"])
	}
	next := props["nextCursor"].(map[string]any)["type"].([]any)
	if len(next) != 2 || next[0] != "string" || next[1] != "null" {
		t.Errorf("nextCursor type = %v, want string or null", next)
	}
	for _, name := range []string{"task_create", "task_update", "task_delete", "whoami", "page_publish"} {
		if tools[name].OutputSchema != nil {
			t.Errorf("%s must not declare an output schema", name)
		}
	}
}

func TestRowSchemaListsEveryExposedFieldAndAllowsNull(t *testing.T) {
	m := Model{Fields: []Field{
		{Name: "id", Type: "uuid", Readable: true},
		{Name: "secret", Type: "text", Readable: false},
		{Name: "status", Type: "text", Readable: true, Enum: []any{"open", "done"}},
		{Name: "meta", Type: "jsonb", Readable: true},
	}}
	row := rowSchema(m)
	props := row["properties"].(schema)
	for _, name := range m.FieldNames() {
		if _, has := props[name]; !has {
			t.Errorf("exposed field %s must be in the row schema", name)
		}
	}
	if got := props["secret"].(schema)["type"]; !slices.Equal(got.([]string), []string{"string", "null"}) {
		t.Errorf("secret type = %v, want string or null", got)
	}
	if got := props["status"].(schema)["enum"].([]any); !slices.Contains(got, nil) || len(got) != 3 {
		t.Errorf("status enum = %v, want the values and null", got)
	}
	if _, typed := props["meta"].(schema)["type"]; typed {
		t.Error("a json field has no type, so it already takes null")
	}
	if _, closed := row["additionalProperties"]; closed {
		t.Error("a client keeps the schema, so a row takes a column added since")
	}
}

func TestListFilterDescriptionsStartWithTheFieldHint(t *testing.T) {
	r := newRig(t, nil)
	tools := toolNames(t, r.connect(t, token(t, "u1", nil)))
	filter := schemaOf(t, tools["task_list"])["properties"].(map[string]any)["filter"].(map[string]any)["properties"].(map[string]any)
	if d := filter["status"].(map[string]any)["description"].(string); !strings.HasPrefix(d, "open, done or archived. <operator>.<value>") {
		t.Errorf("status filter description = %q", d)
	}
	if d := filter["points"].(map[string]any)["description"].(string); !strings.HasPrefix(d, "<operator>.<value>") {
		t.Errorf("a field with no hint starts with the operator hint, got %q", d)
	}
}

func TestFilterHintDoesNotDoubleAFullStop(t *testing.T) {
	d := "Use done when finished."
	got := filterHint(Field{Description: &d})
	if !strings.HasPrefix(got, "Use done when finished. <operator>") {
		t.Errorf("hint = %q", got)
	}
	empty := ""
	if got := filterHint(Field{Description: &empty}); !strings.HasPrefix(got, "<operator>") {
		t.Errorf("an empty description is no hint, got %q", got)
	}
}

func TestUnknownFilterAndOrderFieldsListTheExposedFieldsWithTheirHints(t *testing.T) {
	r := newRig(t, nil)
	cs := r.connect(t, token(t, "u1", nil))
	const want = `unknown field "owner_id" on Task. Fields: id, title (What needs doing), status (open, done or archived), points`
	for name, a := range map[string]args{
		"filter":         {"filter": args{"owner_id": "eq.1"}},
		"order":          {"order": "owner_id"},
		"order with dir": {"order": "owner_id.desc"},
	} {
		res := call(t, cs, "task_list", a)
		if !res.IsError || textOf(res) != want {
			t.Errorf("%s: error = %v %q, want %q", name, res.IsError, textOf(res), want)
		}
	}
	if n := len(r.gw.seen("/rest/")); n != 0 {
		t.Errorf("a refused request must not reach the gateway: %d calls", n)
	}
}

func TestOrderFieldChecksDeferABadDirectionToTheQueryBuilder(t *testing.T) {
	m := modelNamed(t, "Task")
	for _, order := range []string{"title.sideways", ".asc", ""} {
		if err := checkListFields(m, listArgs{order: order}); err != nil {
			t.Errorf("order %q: %v", order, err)
		}
	}
}

func TestListSaysNextCursorIsNullWithoutCursorPaging(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `[{"id":"1"}]`
	out := structured(t, call(t, r.connect(t, token(t, "u1", nil)), "task_list", args{}))
	if string(out["nextCursor"]) != "null" {
		t.Errorf("nextCursor = %s, want null", out["nextCursor"])
	}
	if _, has := out["truncated"]; has {
		t.Error("an answer that fits is not truncated")
	}
}

func TestListRefusesAGatewayAnswerThatIsNotAListOfRows(t *testing.T) {
	r := newRig(t, nil)
	cs := r.connect(t, token(t, "u1", nil))
	r.gw.restBody = `{"not":"a list"}`
	res := call(t, cs, "task_list", args{})
	if !res.IsError || !strings.Contains(textOf(res), "not a list of rows") {
		t.Errorf("result = %v %q", res.IsError, textOf(res))
	}
	r.gw.restBody = `null`
	out := structured(t, call(t, cs, "task_list", args{}))
	if string(out["records"]) != "[]" {
		t.Errorf("records = %s, want []", out["records"])
	}
}

// bigRows builds n records of about size bytes each.
func bigRows(n, size int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"id":"%d","title":"%s"}`, i, strings.Repeat("x", size))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func TestListDropsWholeRecordsFromTheEndToFitTheCap(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = bigRows(100, 3000)
	res := call(t, r.connect(t, token(t, "u1", nil)), "task_list", args{"limit": 100})
	out := structured(t, res)
	var records []map[string]string
	if err := json.Unmarshal(out["records"], &records); err != nil {
		t.Fatal(err)
	}
	if len(records) == 0 || len(records) >= 100 {
		t.Fatalf("kept %d records, want some but not all", len(records))
	}
	for i, rec := range records {
		if rec["id"] != fmt.Sprint(i) {
			t.Fatalf("record %d is %s: records must be dropped from the end", i, rec["id"])
		}
	}
	if string(out["truncated"]) != "true" {
		t.Errorf("truncated = %s", out["truncated"])
	}
	const note = `"Answer cut to fit 131072 bytes. Lower limit, narrow the filter, or page with nextCursor."`
	if string(out["note"]) != note {
		t.Errorf("note = %s", out["note"])
	}
	body := textOf(res)
	if len(body) > maxOutputBytes || len(body) < maxOutputBytes-4000 {
		t.Errorf("answer is %d bytes, want just under %d", len(body), maxOutputBytes)
	}
}

func TestListKeepsEveryRecordWhenTheAnswerFits(t *testing.T) {
	out := map[string]any{"nextCursor": nil}
	var records []json.RawMessage
	if err := json.Unmarshal([]byte(bigRows(2, 10)), &records); err != nil {
		t.Fatal(err)
	}
	if err := fitRecords(out, records); err != nil {
		t.Fatal(err)
	}
	if _, has := out["truncated"]; has || len(out["records"].([]json.RawMessage)) != 2 {
		t.Errorf("out = %v", out)
	}
}

func TestListWithOneRecordOverTheCapAnswersNoneAndSaysTruncated(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = bigRows(1, maxOutputBytes)
	out := structured(t, call(t, r.connect(t, token(t, "u1", nil)), "task_list", args{}))
	if string(out["records"]) != "[]" || string(out["truncated"]) != "true" {
		t.Errorf("records = %s truncated = %s", out["records"], out["truncated"])
	}
}

func TestFitRecordsRefusesARecordThatIsNotJSON(t *testing.T) {
	if err := fitRecords(map[string]any{}, []json.RawMessage{json.RawMessage(`{bad`)}); err == nil {
		t.Error("a record that is not JSON must be refused")
	}
}

func TestAToolOtherThanListNamesTheCapWhenItsAnswerIsTooBig(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `[{"id":"1","title":"` + strings.Repeat("x", maxOutputBytes) + `"}]`
	res := call(t, r.connect(t, token(t, "u1", nil)), "task_get", args{"id": "1"})
	if !res.IsError || !strings.Contains(textOf(res), "131072 byte cap") {
		t.Errorf("result = %v %q", res.IsError, textOf(res))
	}
}
