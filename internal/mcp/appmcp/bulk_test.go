package appmcp

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// bulkManifest is the Task of the shared tool derivation's golden fixture, with an upsert key. Its
// task_bulk tool is in testdata/task_bulk_golden.json, written by the TypeScript derivation, so a
// change on either side that makes the two differ fails here.
const bulkManifest = `{
  "name": "Acme", "instructions": "",
  "models": [
    {"model": "Task", "schema": "public", "table": "task", "description": "A to-do item that belongs to the signed-in user",
     "tool_prefix": "task", "operations": ["read", "create", "update", "delete"], "key": ["id"], "confirm_delete": true, "versions": false,
     "upsert_key": "external_id",
     "fields": [
       {"name": "id", "type": "uuid", "readable": true, "writable": false, "required": false, "enum": null, "description": null},
       {"name": "external_id", "type": "text", "readable": true, "writable": true, "required": true, "enum": null, "description": "The id in the system the task came from"},
       {"name": "title", "type": "text", "readable": true, "writable": true, "required": true, "enum": null, "description": null},
       {"name": "status", "type": "text", "readable": true, "writable": true, "required": false, "enum": ["open", "done"], "description": "open or done"}
     ]}
  ]}`

func bulkRig(t *testing.T) (*rig, *sdk.ClientSession) {
	t.Helper()
	r := newRig(t, nil)
	r.gw.manifest = bulkManifest
	return r, r.connect(t, token(t, "u1", nil))
}

// Same name, title, description, annotations, input and output schema as the TypeScript derivation (spec 5).
func TestBulkToolMatchesTheSharedDerivation(t *testing.T) {
	_, cs := bulkRig(t)
	tool := toolNames(t, cs)["task_bulk"]
	if tool == nil {
		t.Fatal("task_bulk is not listed")
	}
	raw, err := os.ReadFile("testdata/task_bulk_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var want, got map[string]any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	listed, _ := json.Marshal(tool)
	if err := json.Unmarshal(listed, &got); err != nil {
		t.Fatal(err)
	}
	// The Go SDK writes readOnlyHint: false where the TypeScript derivation leaves it out; both mean the same.
	if ann, ok := got["annotations"].(map[string]any); ok && ann["readOnlyHint"] == false {
		delete(ann, "readOnlyHint")
	}
	for _, part := range []string{"name", "title", "description", "annotations", "inputSchema", "outputSchema"} {
		if !reflect.DeepEqual(got[part], want[part]) {
			g, _ := json.MarshalIndent(got[part], "", " ")
			w, _ := json.MarshalIndent(want[part], "", " ")
			t.Errorf("%s differs from the shared derivation\n got: %s\nwant: %s", part, g, w)
		}
	}
}

// _bulk sits right after _update, and the model's resource lists it there.
func TestBulkToolSitsAfterUpdate(t *testing.T) {
	_, cs := bulkRig(t)
	res, err := cs.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: "supatype://models/Task"})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct{ Tools []string }
	if err := json.Unmarshal([]byte(res.Contents[0].Text), &doc); err != nil {
		t.Fatal(err)
	}
	want := []string{"task_list", "task_get", "task_create", "task_update", "task_bulk", "task_delete"}
	if !reflect.DeepEqual(doc.Tools, want) {
		t.Fatalf("tools = %v, want %v", doc.Tools, want)
	}
}

// A model gets _bulk only with an upsert key, create and update both on, no versions, and a write token.
func TestBulkToolIsListedOnlyWhereItCanRun(t *testing.T) {
	for name, tc := range map[string]struct {
		edit   func(string) string
		scopes string
		want   bool
	}{
		"as written":    {func(s string) string { return s }, `"mcp:read","mcp:write"`, true},
		"no upsert key": {func(s string) string { return strings.Replace(s, `"upsert_key": "external_id",`, "", 1) }, `"mcp:read","mcp:write"`, false},
		"no update": {func(s string) string {
			return strings.Replace(s, `"create", "update", "delete"`, `"create", "delete"`, 1)
		}, `"mcp:read","mcp:write"`, false},
		"no create": {func(s string) string {
			return strings.Replace(s, `"create", "update", "delete"`, `"update", "delete"`, 1)
		}, `"mcp:read","mcp:write"`, false},
		"versions":          {func(s string) string { return strings.Replace(s, `"versions": false`, `"versions": true`, 1) }, `"mcp:read","mcp:write"`, false},
		"a read only token": {func(s string) string { return s }, `"mcp:read"`, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil)
			r.gw.manifest = tc.edit(bulkManifest)
			r.gw.verifyBody = `{"sub":"u1","email":"","client_id":"client-1","scopes":[` + tc.scopes + `]}`
			cs := r.connect(t, token(t, "u1", nil))
			if _, got := toolNames(t, cs)["task_bulk"]; got != tc.want {
				t.Errorf("task_bulk listed = %v, want %v", got, tc.want)
			}
		})
	}
}

func bulkArgs(records ...map[string]any) map[string]any {
	list := make([]any, len(records))
	for i, r := range records {
		list[i] = r
	}
	return map[string]any{"records": list}
}

// One call is one gateway call to the table's bulk route, as the user, and the answer comes back as the
// gateway gave it. The audit line says how many records it held and what became of each.
func TestBulkCallSendsOneRequestAndAuditsTheOutcomes(t *testing.T) {
	r, _ := bulkRig(t)
	r.gw.bulkBody = `{"results":[
	  {"key":"a","outcome":"created","record":{"id":"1","external_id":"a","title":"A","status":"open"}},
	  {"key":"b","outcome":"updated","record":{"id":"2","external_id":"b","title":"B","status":"done"}}]}`
	tok := token(t, "u1", nil)
	cs := r.connect(t, tok)
	res := call(t, cs, "task_bulk", bulkArgs(
		map[string]any{"external_id": "a", "title": "A"}, map[string]any{"external_id": "b", "status": "done"}))
	out := structured(t, res)
	var results []bulkResult
	if err := json.Unmarshal(out["results"], &results); err != nil || len(results) != 2 || results[0].Outcome != "created" || results[1].Outcome != "updated" {
		t.Fatalf("results = %s (%v)", out["results"], err)
	}
	seen := r.gw.seen("/app-mcp/bulk/")
	if len(seen) != 1 || seen[0].Method != "POST" || seen[0].URI != "/app-mcp/bulk/task" || seen[0].Auth != tok || !seen[0].Proved {
		t.Fatalf("gateway saw %+v, want one proven POST /app-mcp/bulk/task as the user", seen)
	}
	var sent struct{ Records []map[string]any }
	if err := json.Unmarshal([]byte(seen[0].Body), &sent); err != nil || len(sent.Records) != 2 || sent.Records[1]["status"] != "done" {
		t.Fatalf("body = %s", seen[0].Body)
	}
	entry := lastAudit(t, r, "task_bulk")
	if entry.Records != 2 || entry.Outcomes != "created,updated" || entry.Operation != "bulk" || entry.Model != "Task" || entry.Result != mcpserver.ResultOK {
		t.Errorf("audit = %+v, want 2 records, created,updated, operation bulk", entry)
	}
}

func lastAudit(t *testing.T, r *rig, tool string) mcpserver.AuditEntry {
	t.Helper()
	all := r.audit.all()
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].Tool == tool {
			return all[i]
		}
	}
	t.Fatalf("no audit line for %s in %v", tool, all)
	return mcpserver.AuditEntry{}
}

// What the schema cannot say is checked before the gateway is called: nothing is sent for a bad call.
func TestBulkCallRefusesABadCallBeforeTheGateway(t *testing.T) {
	r, cs := bulkRig(t)
	many := make([]map[string]any, 51)
	for i := range many {
		many[i] = map[string]any{"external_id": "k"}
	}
	for name, args := range map[string]map[string]any{
		"no records":         {"records": []any{}},
		"51 records":         bulkArgs(many...),
		"no key":             bulkArgs(map[string]any{"title": "x"}),
		"unknown field":      bulkArgs(map[string]any{"external_id": "a", "nope": 1}),
		"field not writable": bulkArgs(map[string]any{"external_id": "a", "id": "x"}),
		"value outside enum": bulkArgs(map[string]any{"external_id": "a", "status": "archived"}),
		"not an object":      {"records": []any{"a"}},
		"extra argument":     {"records": []any{map[string]any{"external_id": "a"}}, "dry_run": true},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(r.gw.seen("/app-mcp/bulk/"))
			if res := call(t, cs, "task_bulk", args); !res.IsError {
				t.Fatalf("answer = %s, want a tool error", textOf(res))
			}
			if got := len(r.gw.seen("/app-mcp/bulk/")); got != before {
				t.Errorf("the gateway was called for a bad call")
			}
		})
	}
	if e := lastAudit(t, r, "task_bulk"); e.Result != mcpserver.ResultError {
		t.Errorf("audit result = %s, want error", e.Result)
	}
}

// A refusal from the gateway is a tool error that says why and which record, and the audit line still
// records how many records the call held.
func TestBulkCallTellsTheAgentWhyTheGatewayRefused(t *testing.T) {
	r, cs := bulkRig(t)
	for name, tc := range map[string]struct {
		status int
		body   string
		want   []string
	}{
		"conflict":  {409, `{"error":"conflict","key":"b"}`, []string{"nothing was written", `record "b"`}},
		"changed":   {409, `{"error":"changed","key":"b"}`, []string{"send the call again", `record "b"`}},
		"forbidden": {403, `{"error":"forbidden","key":"b"}`, []string{"access rules", `record "b"`}},
		"invalid":   {400, `{"error":"invalid_record","key":"b","message":"null value in column"}`, []string{"refused a record", "null value in column"}},
		"busy":      {503, `{"error":"busy"}`, []string{"busy"}},
		"duplicate": {400, `{"error":"duplicate_key","key":"a"}`, []string{"same key"}},
	} {
		t.Run(name, func(t *testing.T) {
			r.gw.bulkStatus, r.gw.bulkBody = tc.status, tc.body
			res := call(t, cs, "task_bulk", bulkArgs(map[string]any{"external_id": "a"}, map[string]any{"external_id": "b"}))
			if !res.IsError {
				t.Fatalf("answer = %s, want a tool error", textOf(res))
			}
			for _, w := range tc.want {
				if !strings.Contains(textOf(res), w) {
					t.Errorf("error %q lacks %q", textOf(res), w)
				}
			}
			if e := lastAudit(t, r, "task_bulk"); e.Records != 2 {
				t.Errorf("audit = %+v, want 2 records", e)
			}
		})
	}
	r.gw.bulkStatus, r.gw.bulkBody = 403, `{"error":"insufficient_scope"}`
	if e := call(t, cs, "task_bulk", bulkArgs(map[string]any{"external_id": "a"})); !e.IsError {
		t.Error("a 403 must be a tool error")
	}
	if e := lastAudit(t, r, "task_bulk"); e.Result != mcpserver.ResultDenied {
		t.Errorf("a 403 is audited as %s, want denied", e.Result)
	}
}

// The records are written when the gateway answers, so an answer too big for one result is not an error:
// it says what happened and where to read the records.
func TestBulkCallThatAnswersTooMuchStillSucceeds(t *testing.T) {
	r, cs := bulkRig(t)
	big := strings.Repeat("x", 4000)
	var results []string
	var recs []map[string]any
	for i := 0; i < 50; i++ {
		results = append(results, `{"key":"k","outcome":"created","record":{"id":"1","external_id":"k","title":"`+big+`","status":"open"}}`)
		recs = append(recs, map[string]any{"external_id": "k"})
	}
	r.gw.bulkBody = `{"results":[` + strings.Join(results, ",") + `]}`
	res := call(t, cs, "task_bulk", bulkArgs(recs...))
	if res.IsError || res.StructuredContent != nil {
		t.Fatalf("isError=%v structured=%v, want a plain text answer", res.IsError, res.StructuredContent != nil)
	}
	if text := textOf(res); !strings.Contains(text, "50 records written") || !strings.Contains(text, "task_get") {
		t.Errorf("text = %q, want what happened and where to read the records", text)
	}
	if e := lastAudit(t, r, "task_bulk"); e.Records != 50 || e.Result != mcpserver.ResultOK {
		t.Errorf("audit = %+v, want 50 records and ok", e)
	}
}

// A gateway that answers a different number of results than records sent is a failure, not a success.
func TestBulkCallRefusesAnAnswerThatDoesNotMatchTheRecords(t *testing.T) {
	r, cs := bulkRig(t)
	r.gw.bulkBody = `{"results":[]}`
	if res := call(t, cs, "task_bulk", bulkArgs(map[string]any{"external_id": "a"})); !res.IsError {
		t.Fatalf("answer = %s, want a tool error", textOf(res))
	}
}
