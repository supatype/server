package appmcp

import (
	"encoding/json"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// nestedManifest is the spec's example: an Interface that writes its InterfaceField children through
// the "fields" relation. The gateway sends the children only when its transaction path is on.
const nestedManifest = `{
  "name": "Acme", "instructions": "",
  "models": [
    {"model": "Interface", "schema": "public", "table": "interface", "description": "A data interface the user designs",
     "tool_prefix": "interface", "operations": ["read", "create", "update"], "key": ["id"], "confirm_delete": true, "versions": false,
     "children": [
       {"field": "fields", "table": "interface_field", "schema": "public", "foreign_key": ["interface_id"], "references": ["id"], "ops": ["create", "update", "delete"], "max": 50}
     ],
     "fields": [
       {"name": "id", "type": "uuid", "readable": true, "writable": false, "required": false, "enum": null, "description": null},
       {"name": "name", "type": "text", "readable": true, "writable": true, "required": true, "enum": null, "description": null}
     ]},
    {"model": "InterfaceField", "schema": "public", "table": "interface_field", "description": "One field of an interface",
     "tool_prefix": "interface_field", "operations": ["read", "create", "update", "delete"], "key": ["id"], "confirm_delete": true, "versions": false,
     "fields": [
       {"name": "id", "type": "uuid", "readable": true, "writable": false, "required": false, "enum": null, "description": null},
       {"name": "interface_id", "type": "uuid", "readable": true, "writable": true, "required": true, "enum": null, "description": null},
       {"name": "name", "type": "text", "readable": true, "writable": true, "required": true, "enum": null, "description": null},
       {"name": "type", "type": "text", "readable": true, "writable": true, "required": true, "enum": ["text", "number", "money", "date"], "description": null}
     ]}
  ]}`

func nestedRig(t *testing.T, edit func(string) string) (*rig, *sdk.ClientSession) {
	t.Helper()
	r := newRig(t, nil)
	r.gw.manifest = nestedManifest
	if edit != nil {
		r.gw.manifest = edit(nestedManifest)
	}
	return r, r.connect(t, token(t, "u1", nil))
}

func properties(t *testing.T, tool *sdk.Tool) map[string]any {
	t.Helper()
	props, _ := schemaOf(t, tool)["properties"].(map[string]any)
	return props
}

func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%v is not an object", v)
	}
	return m
}

func propNames(m map[string]any) []string {
	var names []string
	for k := range m {
		names = append(names, k)
	}
	return names
}

func TestCreateSchemaOffersTheChildrenAsAListWithoutTheForeignKey(t *testing.T) {
	_, cs := nestedRig(t, nil)
	fields := asMap(t, properties(t, toolNames(t, cs)["interface_create"])["fields"])
	if fields["type"] != "array" || fields["maxItems"] != float64(50) {
		t.Fatalf("fields = %v, want an array of at most 50", fields)
	}
	if d, _ := fields["description"].(string); !strings.Contains(d, "filled in for you") {
		t.Errorf("description %q must say the parent link is filled in", d)
	}
	items := asMap(t, fields["items"])
	got := asMap(t, items["properties"])
	if _, has := got["interface_id"]; has || len(got) != 2 || got["name"] == nil || got["type"] == nil {
		t.Errorf("item properties = %v, want name and type only", propNames(got))
	}
	if req, _ := items["required"].([]any); len(req) != 2 {
		t.Errorf("required = %v, want name and type", items["required"])
	}
}

func TestUpdateSchemaOffersCreateUpdateAndDeleteLists(t *testing.T) {
	_, cs := nestedRig(t, nil)
	props := properties(t, toolNames(t, cs)["interface_update"])
	fields := asMap(t, props["fields"])
	ops := asMap(t, fields["properties"])
	if len(ops) != 3 || fields["additionalProperties"] != false {
		t.Fatalf("ops = %v, want create, update and delete", propNames(ops))
	}
	create := asMap(t, asMap(t, ops["create"])["items"])
	if _, has := asMap(t, create["properties"])["interface_id"]; has {
		t.Error("a created child must not take its foreign key")
	}
	update := asMap(t, asMap(t, ops["update"])["items"])
	up := asMap(t, update["properties"])
	if up["id"] == nil || up["name"] == nil || up["interface_id"] != nil {
		t.Errorf("update item = %v, want the key and the writable fields, no foreign key", propNames(up))
	}
	if req, _ := update["required"].([]any); len(req) != 1 || req[0] != "id" {
		t.Errorf("update required = %v, want only the key", update["required"])
	}
	del := asMap(t, asMap(t, ops["delete"])["items"])
	if dp := asMap(t, del["properties"]); len(dp) != 1 || dp["id"] == nil {
		t.Errorf("delete item = %v, want the key only", propNames(dp))
	}
	if asMap(t, ops["create"])["maxItems"] != float64(50) {
		t.Error("each list is capped at max")
	}
	if props["confirm"] == nil {
		t.Error("the update asks for confirm when a child delete needs one")
	}
}

func TestOnlyTheListedOpsAreOfferedAndConfirmFollowsDelete(t *testing.T) {
	_, cs := nestedRig(t, func(s string) string {
		return strings.Replace(s, `"ops": ["create", "update", "delete"]`, `"ops": ["create"]`, 1)
	})
	props := properties(t, toolNames(t, cs)["interface_update"])
	ops := asMap(t, asMap(t, props["fields"])["properties"])
	if len(ops) != 1 || ops["create"] == nil {
		t.Errorf("ops = %v, want create only", propNames(ops))
	}
	if props["confirm"] != nil {
		t.Error("confirm is only offered when a child delete can need it")
	}
}

func TestConfirmIsNotOfferedWhenTheChildModelDoesNotConfirmDeletes(t *testing.T) {
	_, cs := nestedRig(t, func(s string) string {
		i := strings.Index(s, `"model": "InterfaceField"`)
		return s[:i] + strings.Replace(s[i:], `"confirm_delete": true`, `"confirm_delete": false`, 1)
	})
	if properties(t, toolNames(t, cs)["interface_update"])["confirm"] != nil {
		t.Error("confirm must not be offered for a child model with confirmation off")
	}
}

func TestARelationWhoseChildModelIsNotExposedIsLeftOut(t *testing.T) {
	_, cs := nestedRig(t, func(s string) string {
		return strings.Replace(s, `"table": "interface_field", "schema": "public", "foreign_key"`, `"table": "gone", "schema": "public", "foreign_key"`, 1)
	})
	tools := toolNames(t, cs)
	for _, name := range []string{"interface_create", "interface_update"} {
		if properties(t, tools[name])["fields"] != nil {
			t.Errorf("%s offers a relation whose child is not in the manifest", name)
		}
	}
}

// N-T16: with the data pool off the gateway sends no children, so no tool offers them and a plain create
// still goes through REST.
func TestWithoutChildrenInTheManifestNoToolOffersThemAndAPlainCreateWorks(t *testing.T) {
	r, cs := nestedRig(t, func(s string) string {
		i, j := strings.Index(s, `"children": [`), strings.Index(s, `"fields": [`)
		return s[:i] + s[j:]
	})
	tools := toolNames(t, cs)
	for _, name := range []string{"interface_create", "interface_update"} {
		if properties(t, tools[name])["fields"] != nil || properties(t, tools[name])["confirm"] != nil {
			t.Errorf("%s offers children without the manifest declaring them", name)
		}
	}
	r.gw.restBody = `[{"id":"i1","name":"Invoice"}]`
	structured(t, call(t, cs, "interface_create", args{"name": "Invoice"}))
	if len(r.gw.seen("/rest/v1/interface")) != 1 || len(r.gw.seen("/app-mcp/nested/")) != 0 {
		t.Errorf("a plain create must be one REST call, saw %d rest and %d nested", len(r.gw.seen("/rest/v1/interface")), len(r.gw.seen("/app-mcp/nested/")))
	}
}

// A call that sends no children is the REST write it was before, on a model that declares children.
func TestAPlainCallOnAModelWithChildrenIsUnchanged(t *testing.T) {
	r, cs := nestedRig(t, nil)
	r.gw.restBody = `[{"id":"i1","name":"Invoice"}]`
	structured(t, call(t, cs, "interface_create", args{"name": "Invoice"}))
	structured(t, call(t, cs, "interface_update", args{"id": "i1", "name": "Invoice v2", "fields": map[string]any{}}))
	rest := r.gw.seen("/rest/v1/interface")
	if len(rest) != 2 || rest[0].Method != "POST" || rest[1].Method != "PATCH" || len(r.gw.seen("/app-mcp/nested/")) != 0 {
		t.Fatalf("saw %+v, want a POST and a PATCH over REST and no nested call", rest)
	}
}

// N-T7: the agent sends the foreign key, or a field the child does not expose. The error names the path and
// nothing is sent.
func TestAChildCarryingItsForeignKeyOrAnUnknownFieldIsRefusedWithItsPath(t *testing.T) {
	r, cs := nestedRig(t, nil)
	for name, tc := range map[string]struct {
		tool string
		args args
		want []string
	}{
		"fk on create": {"interface_create", args{"name": "I", "fields": []any{
			map[string]any{"name": "a", "type": "text"}, map[string]any{"name": "b", "type": "text", "interface_id": "x"}}}, []string{"fields[1]", "interface_id", "filled in for you"}},
		"fk on update create": {"interface_update", args{"id": "i1", "fields": map[string]any{"create": []any{
			map[string]any{"name": "a", "type": "text", "interface_id": "x"}}}}, []string{"fields.create[0]", "interface_id", "filled in for you"}},
		"fk on update": {"interface_update", args{"id": "i1", "fields": map[string]any{"update": []any{
			map[string]any{"id": "f1", "interface_id": "x"}}}}, []string{"fields.update[0]", "interface_id", "filled in for you"}},
		"fk on delete": {"interface_update", args{"id": "i1", "confirm": true, "fields": map[string]any{"delete": []any{
			map[string]any{"id": "f1", "interface_id": "x"}}}}, []string{"fields.delete[0]", "interface_id", "filled in for you"}},
		"unknown field":    {"interface_create", args{"name": "I", "fields": []any{map[string]any{"name": "a", "type": "text", "nope": 1}}}, []string{"fields[0]", "nope"}},
		"missing required": {"interface_create", args{"name": "I", "fields": []any{map[string]any{"name": "a"}}}, []string{"fields[0]", "type"}},
		"bad enum":         {"interface_create", args{"name": "I", "fields": []any{map[string]any{"name": "a", "type": "blob"}}}, []string{"fields[0]", "type"}},
		"update no key":    {"interface_update", args{"id": "i1", "fields": map[string]any{"update": []any{map[string]any{"name": "x"}}}}, []string{"fields.update[0]", "id"}},
		"unknown op":       {"interface_update", args{"id": "i1", "fields": map[string]any{"replace": []any{}}}, []string{"replace"}},
		"too many":         {"interface_create", args{"name": "I", "fields": manyFields(51)}, []string{"fields", "50"}},
	} {
		t.Run(name, func(t *testing.T) {
			res := call(t, cs, tc.tool, tc.args)
			if !res.IsError {
				t.Fatalf("answer = %s, want a tool error", textOf(res))
			}
			for _, w := range tc.want {
				if !strings.Contains(textOf(res), w) {
					t.Errorf("error %q lacks %q", textOf(res), w)
				}
			}
		})
	}
	if n := len(r.gw.seen("/app-mcp/nested/")) + len(r.gw.seen("/rest/v1/")); n != 0 {
		t.Errorf("a refused call reached the gateway %d times", n)
	}
}

func manyFields(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = map[string]any{"name": "f", "type": "text"}
	}
	return out
}

func sentNested(t *testing.T, r *rig) string {
	t.Helper()
	seen := r.gw.seen("/app-mcp/nested/")
	if len(seen) != 1 || seen[0].Method != "POST" || seen[0].URI != "/app-mcp/nested/interface" || !seen[0].Proved {
		t.Fatalf("gateway saw %+v, want one proven POST /app-mcp/nested/interface", seen)
	}
	return seen[0].Body
}

func sameJSON(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("sent %q: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if string(gb) != string(wb) {
		t.Errorf("body\n got: %s\nwant: %s", gb, wb)
	}
}

// The body is exactly the spec's 5.1 contract, and the answer comes back as the spec's section 4 shape.
func TestACreateWithChildrenPostsTheContractBodyAndAnswersWithTheChildren(t *testing.T) {
	r, cs := nestedRig(t, nil)
	r.gw.nestedBody = `{"record":{"id":"i1","name":"Invoice"},"children":{"fields":{"created":[{"id":"f1","name":"total","type":"money"}],"updated":[],"deleted":[]}}}`
	out := structured(t, call(t, cs, "interface_create", args{"name": "Invoice", "fields": []any{map[string]any{"name": "total", "type": "money"}}}))
	sameJSON(t, sentNested(t, r), `{"op":"create","record":{"name":"Invoice"},"children":{"fields":{"create":[{"name":"total","type":"money"}]}}}`)
	sameJSON(t, string(out["record"]), `{"id":"i1","name":"Invoice"}`)
	sameJSON(t, string(out["fields"]), `{"created":[{"id":"f1","name":"total","type":"money"}],"updated":[],"deleted":[]}`)
	if len(r.gw.seen("/rest/v1/")) != 0 {
		t.Error("a create with children must not also write over REST")
	}
}

func TestAnUpdateWithChildrenPostsTheContractBody(t *testing.T) {
	r, cs := nestedRig(t, nil)
	r.gw.nestedBody = `{"record":{"id":"i1","name":"Invoice v2"},"children":{"fields":{"created":[],"updated":[],"deleted":[{"id":"c3d4"}]}}}`
	structured(t, call(t, cs, "interface_update", args{"id": "i1", "name": "Invoice v2", "confirm": true, "fields": map[string]any{
		"create": []any{map[string]any{"name": "notes", "type": "text"}},
		"update": []any{map[string]any{"id": "a1b2", "name": "grand_total"}},
		"delete": []any{map[string]any{"id": "c3d4"}},
	}}))
	sameJSON(t, sentNested(t, r), `{"op":"update","key":{"id":"i1"},"record":{"name":"Invoice v2"},"children":{"fields":{
	  "create":[{"name":"notes","type":"text"}],"update":[{"id":"a1b2","name":"grand_total"}],"delete":[{"id":"c3d4"}]}}}`)
}

// An update that changes only children sends an empty record, and an answer with no record says so by
// leaving it out.
func TestAnUpdateOfChildrenAloneSendsAnEmptyRecord(t *testing.T) {
	r, cs := nestedRig(t, nil)
	r.gw.nestedBody = `{"children":{"fields":{"created":[{"id":"f9"}],"updated":[],"deleted":[]}}}`
	out := structured(t, call(t, cs, "interface_update", args{"id": "i1", "fields": map[string]any{"create": []any{map[string]any{"name": "n", "type": "text"}}}}))
	sameJSON(t, sentNested(t, r), `{"op":"update","key":{"id":"i1"},"record":{},"children":{"fields":{"create":[{"name":"n","type":"text"}]}}}`)
	if _, has := out["record"]; has || out["fields"] == nil {
		t.Errorf("answer = %v, want the children and no record", out)
	}
}

// N-T9: a client that cannot be asked gets the refusal, and nothing is sent.
func TestAChildDeleteWithoutElicitationAsksForConfirmTrue(t *testing.T) {
	r := newRig(t, nil)
	r.gw.manifest = nestedManifest
	cs := r.connectAs(t, token(t, "u1", nil), clientOpts{version: newProtocol})
	res := call(t, cs, "interface_update", args{"id": "i1", "fields": map[string]any{"delete": []any{map[string]any{"id": "f1"}}}})
	if !res.IsError || !strings.Contains(textOf(res), "confirm: true") {
		t.Fatalf("answer = %s, want the refusal asking for confirm: true", textOf(res))
	}
	if n := len(r.gw.seen("/app-mcp/nested/")); n != 0 {
		t.Errorf("an unconfirmed delete reached the gateway %d times", n)
	}
}

// N-T10: one question for the whole call, naming the count and the parent. Declined sends nothing;
// accepted runs the call once.
func TestAChildDeleteAsksOneQuestionAndRunsOnlyWhenAccepted(t *testing.T) {
	del := args{"id": "i1", "fields": map[string]any{
		"create": []any{map[string]any{"name": "n", "type": "text"}},
		"delete": []any{map[string]any{"id": "f1"}, map[string]any{"id": "f2"}, map[string]any{"id": "f3"}},
	}}
	for name, say := range map[string]answer{"decline": no, "cancel": cancel} {
		r := newRig(t, nil)
		r.gw.manifest = nestedManifest
		q := &asked{}
		cs := r.connectAs(t, token(t, "u1", nil), clientOpts{version: newProtocol, handler: q.handler(say)})
		res := call(t, cs, "interface_update", del)
		if res.IsError || !strings.Contains(textOf(res), "The person said no") {
			t.Fatalf("%s: answer = %s, want the decline answer", name, textOf(res))
		}
		if q.n.Load() != 1 || q.message.Load() != "Delete 3 InterfaceField records of Interface i1?" {
			t.Errorf("%s: asked %d times, message %v", name, q.n.Load(), q.message.Load())
		}
		if n := len(r.gw.seen("/app-mcp/nested/")); n != 0 {
			t.Errorf("%s: a declined call reached the gateway %d times", name, n)
		}
	}
	r := newRig(t, nil)
	r.gw.manifest = nestedManifest
	r.gw.nestedBody = `{"children":{"fields":{"created":[],"updated":[],"deleted":[]}}}`
	q := &asked{}
	cs := r.connectAs(t, token(t, "u1", nil), clientOpts{version: newProtocol, handler: q.handler(yes)})
	structured(t, call(t, cs, "interface_update", del))
	if q.n.Load() != 1 || len(r.gw.seen("/app-mcp/nested/")) != 1 {
		t.Errorf("accepted: asked %d times, nested calls %d, want 1 and 1", q.n.Load(), len(r.gw.seen("/app-mcp/nested/")))
	}
}

// Creates and updates of children never ask, and neither does a delete on a child model with
// confirmation off, and confirm: true skips the question.
func TestOnlyAConfirmingChildDeleteAsks(t *testing.T) {
	cases := map[string]struct {
		edit func(string) string
		args args
	}{
		"create and update": {nil, args{"id": "i1", "fields": map[string]any{"update": []any{map[string]any{"id": "f1", "name": "x"}}}}},
		"confirm true":      {nil, args{"id": "i1", "confirm": true, "fields": map[string]any{"delete": []any{map[string]any{"id": "f1"}}}}},
		"confirmation off": {func(s string) string {
			i := strings.Index(s, `"model": "InterfaceField"`)
			return s[:i] + strings.Replace(s[i:], `"confirm_delete": true`, `"confirm_delete": false`, 1)
		}, args{"id": "i1", "fields": map[string]any{"delete": []any{map[string]any{"id": "f1"}}}}},
	}
	for name, tc := range cases {
		r := newRig(t, nil)
		r.gw.manifest = nestedManifest
		if tc.edit != nil {
			r.gw.manifest = tc.edit(nestedManifest)
		}
		q := &asked{}
		cs := r.connectAs(t, token(t, "u1", nil), clientOpts{version: newProtocol, handler: q.handler(no)})
		res := call(t, cs, "interface_update", tc.args)
		if res.IsError || q.n.Load() != 0 || len(r.gw.seen("/app-mcp/nested/")) != 1 {
			t.Errorf("%s: error=%v asked=%d nested=%d, want a call with no question", name, res.IsError, q.n.Load(), len(r.gw.seen("/app-mcp/nested/")))
		}
	}
}

// A gateway refusal is a tool error that keeps the path of the row at fault.
func TestAGatewayRefusalKeepsThePathOfTheRowAtFault(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   []string
	}{
		"not found":    {404, `{"error":"not_found","path":"fields.update[0]"}`, []string{"fields.update[0]", "not_found"}},
		"forbidden":    {403, `{"error":"forbidden","path":"fields.create[2]"}`, []string{"fields.create[2]", "forbidden"}},
		"duplicate":    {400, `{"error":"duplicate_key","path":"fields.delete[1]"}`, []string{"fields.delete[1]", "same key"}},
		"hook invalid": {502, `{"error":"hook_invalid","path":"fields.create[0]"}`, []string{"fields.create[0]", "hook_invalid"}},
		"too many":     {400, `{"error":"too_many","path":"fields","max":50}`, []string{"fields", "50"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, cs := nestedRig(t, nil)
			r.gw.nestedStatus, r.gw.nestedBody = tc.status, tc.body
			res := call(t, cs, "interface_create", args{"name": "I", "fields": []any{map[string]any{"name": "a", "type": "text"}}})
			if !res.IsError {
				t.Fatalf("answer = %s, want a tool error", textOf(res))
			}
			for _, w := range tc.want {
				if !strings.Contains(textOf(res), w) {
					t.Errorf("error %q lacks %q", textOf(res), w)
				}
			}
		})
	}
}

// A parent the caller may not update answers forbidden with an empty path: the error says so without a path.
func TestAParentRefusalHasNoPath(t *testing.T) {
	r, cs := nestedRig(t, nil)
	r.gw.nestedStatus, r.gw.nestedBody = 403, `{"error":"forbidden","path":""}`
	res := call(t, cs, "interface_update", args{"id": "i1", "fields": map[string]any{"create": []any{map[string]any{"name": "a", "type": "text"}}}})
	if !res.IsError || strings.Contains(textOf(res), " at ") || !strings.Contains(textOf(res), "forbidden") {
		t.Errorf("answer = %s, want a forbidden error with no path", textOf(res))
	}
}

// The write is committed when the gateway answers, so an answer over the cap is a note, not an error.
func TestAnOversizedNestedAnswerIsANoteNotAnError(t *testing.T) {
	r, cs := nestedRig(t, nil)
	big := strings.Repeat("x", 4000)
	var rows []string
	for i := 0; i < 50; i++ {
		rows = append(rows, `{"id":"f","name":"`+big+`"}`)
	}
	r.gw.nestedBody = `{"record":{"id":"i1"},"children":{"fields":{"created":[` + strings.Join(rows, ",") + `],"updated":[],"deleted":[]}}}`
	res := call(t, cs, "interface_create", args{"name": "I", "fields": []any{map[string]any{"name": "a", "type": "text"}}})
	if res.IsError || !strings.Contains(textOf(res), "Done") {
		t.Errorf("answer = %s (error %v), want a note saying the write is done", textOf(res), res.IsError)
	}
}

// compositeKeyChild makes the child's key (interface_id, position): the foreign key is part of it, so the
// parent supplies that column and a record inside one parent is named by position alone.
func compositeKeyChild(m string) string {
	m = strings.Replace(m, `"tool_prefix": "interface_field", "operations": ["read", "create", "update", "delete"], "key": ["id"]`,
		`"tool_prefix": "interface_field", "operations": ["read", "create", "update", "delete"], "key": ["interface_id", "position"]`, 1)
	return strings.Replace(m, `{"name": "interface_id", "type": "uuid"`,
		`{"name": "position", "type": "text", "readable": true, "writable": false, "required": false, "enum": null, "description": null},
       {"name": "interface_id", "type": "uuid"`, 1)
}

func TestAChildWhoseKeyHoldsTheForeignKeyIsAddressedByTheRestOfItsKey(t *testing.T) {
	r, cs := nestedRig(t, compositeKeyChild)
	items := func(op string) map[string]any {
		ops := asMap(t, asMap(t, properties(t, toolNames(t, cs)["interface_update"])["fields"])["properties"])
		return asMap(t, asMap(t, ops[op])["items"])
	}
	for _, op := range []string{"update", "delete"} {
		props := asMap(t, items(op)["properties"])
		req, _ := items(op)["required"].([]any)
		if props["position"] == nil || props["interface_id"] != nil || len(req) != 1 || req[0] != "position" {
			t.Errorf("%s item = %v required %v, want position as the key and no foreign key", op, propNames(props), req)
		}
	}
	r.gw.nestedBody = `{"children":{"fields":{"created":[],"updated":[{"position":"1"}],"deleted":[{"position":"2"}]}}}`
	structured(t, call(t, cs, "interface_update", args{"id": "i1", "confirm": true, "fields": map[string]any{
		"update": []any{map[string]any{"position": "1", "name": "renamed"}},
		"delete": []any{map[string]any{"position": "2"}},
	}}))
	sameJSON(t, sentNested(t, r), `{"op":"update","key":{"id":"i1"},"record":{},"children":{"fields":{
	  "update":[{"position":"1","name":"renamed"}],"delete":[{"position":"2"}]}}}`)
}

// The question names one record in the singular.
func TestAOneChildDeleteQuestionSaysRecord(t *testing.T) {
	r := newRig(t, nil)
	r.gw.manifest = nestedManifest
	q := &asked{}
	cs := r.connectAs(t, token(t, "u1", nil), clientOpts{version: newProtocol, handler: q.handler(no)})
	call(t, cs, "interface_update", args{"id": "i1", "fields": map[string]any{"delete": []any{map[string]any{"id": "f1"}}}})
	if got := q.message.Load(); got != "Delete 1 InterfaceField record of Interface i1?" {
		t.Errorf("message = %v", got)
	}
}

// The app MCP offers lists only: a has-one a manifest hands it is left out of every tool, as a relation
// whose child is not exposed is.
func TestAHasOneRelationIsLeftOutOfEveryTool(t *testing.T) {
	_, cs := nestedRig(t, func(s string) string {
		return strings.Replace(s, `{"field": "fields", "table"`, `{"field": "fields", "kind": "hasOne", "table"`, 1)
	})
	tools := toolNames(t, cs)
	for _, name := range []string{"interface_create", "interface_update"} {
		if properties(t, tools[name])["fields"] != nil {
			t.Errorf("%s offers a has-one relation as a list", name)
		}
	}
}
