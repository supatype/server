package gateway

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

// Nested writes (phase 4, session P3): the checks and the plan of POST /app-mcp/nested/{table} that
// need no database. The route's own tests are in appmcp_nested_test.go.

const rw = "mcp:read mcp:write"

// nestedAppMCP is a project with an interface and its fields, the case the phase is for.
func nestedAppMCP(mutate func(parent, child *proxy.AppMCPModel)) *proxy.AppMCP {
	parent := proxy.AppMCPModel{
		Model: "Interface", Schema: "public", Table: "interface", ToolPrefix: "interface",
		Operations: []string{"read", "create", "update"}, Key: []string{"id"},
		Fields: []proxy.AppMCPField{
			{Name: "id", Type: "uuid", Readable: true},
			{Name: "name", Type: "text", Readable: true, Writable: true},
		},
		Children: []proxy.AppMCPChild{{
			Field: "fields", Table: "interface_field", Schema: "public", ForeignKey: []string{"interface_id"},
			References: []string{"id"}, Ops: []string{"create", "update", "delete"}, Max: 5,
		}},
	}
	child := proxy.AppMCPModel{
		Model: "InterfaceField", Schema: "public", Table: "interface_field", ToolPrefix: "interface_field",
		Operations: []string{"read", "create", "update", "delete"}, Key: []string{"id"},
		Fields: []proxy.AppMCPField{
			{Name: "id", Type: "uuid", Readable: true},
			{Name: "interface_id", Type: "uuid", Readable: true, Writable: true},
			{Name: "name", Type: "text", Readable: true, Writable: true},
			{Name: "type", Type: "text", Readable: true, Writable: true},
		},
	}
	if mutate != nil {
		mutate(&parent, &child)
	}
	return &proxy.AppMCP{Enabled: true, Name: "Acme", Models: []proxy.AppMCPModel{parent, child}}
}

func nestedRead(t *testing.T, app *proxy.AppMCP, table, body, scopes string) (*nestedCall, *appRefusal) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/app-mcp/nested/"+table, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return readNested(r, app, "public", table, strings.Fields(scopes))
}

const pid = `"6f1c0000-0000-0000-0000-000000000001"`

// fieldRows is n create rows of the fields relation.
func fieldRows(n int) string {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = `{"name":"f` + strings.Repeat("x", i) + `"}`
	}
	return "[" + strings.Join(rows, ",") + "]"
}

func TestANestedCallIsHeldToTheManifest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(parent, child *proxy.AppMCPModel)
		app    func(*proxy.AppMCP)
		body   string
		scopes string
		status int
		code   string
		column string
	}{
		{name: "T15 a parent that keeps drafts", mutate: func(p, _ *proxy.AppMCPModel) { p.Drafts = true },
			body: `{"op":"create","record":{},"children":{"fields":{"create":[{"name":"a"}]}}}`, status: 400, code: "not_exposed"},
		{name: "T15 a child that keeps drafts", mutate: func(_, c *proxy.AppMCPModel) { c.Drafts = true },
			body: `{"op":"create","record":{},"children":{"fields":{"create":[{"name":"a"}]}}}`, status: 400, code: "not_exposed", column: "fields"},
		{name: "T17 a read only token", body: `{"op":"update","key":{"id":` + pid + `},"children":{"fields":{"create":[{"name":"a"}]}}}`,
			scopes: "mcp:read", status: 403, code: "insufficient_scope"},
		{name: "a parent that is not exposed for the op", mutate: func(p, _ *proxy.AppMCPModel) { p.Operations = []string{"read", "update"} },
			body: `{"op":"create","children":{"fields":{"create":[{"name":"a"}]}}}`, status: 403, code: "not_exposed"},
		{name: "a parent switched off for the op", app: func(a *proxy.AppMCP) {
			a.DisabledOperations = map[string]proxy.DisabledOps{"Interface": {Operations: []string{"update"}}}
		}, body: `{"op":"update","key":{"id":` + pid + `},"children":{"fields":{"create":[{"name":"a"}]}}}`, status: 403, code: "not_exposed"},
		{name: "a child switched off for the op", app: func(a *proxy.AppMCP) {
			a.DisabledOperations = map[string]proxy.DisabledOps{"InterfaceField": {Operations: []string{"delete"}}}
		}, body: `{"op":"update","key":{"id":` + pid + `},"children":{"fields":{"delete":[{"id":"a"}]}}}`, status: 400, code: "not_exposed", column: "fields"},
		{name: "a relation that is not declared", body: `{"op":"create","children":{"owners":{"create":[{"name":"a"}]}}}`, status: 400, code: "not_exposed", column: "owners"},
		{name: "an op the relation does not list", mutate: func(p, _ *proxy.AppMCPModel) { p.Children[0].Ops = []string{"create"} },
			body: `{"op":"update","key":{"id":` + pid + `},"children":{"fields":{"delete":[{"id":"a"}]}}}`, status: 400, code: "not_exposed", column: "fields"},
		{name: "a child model that does not expose the op", mutate: func(_, c *proxy.AppMCPModel) { c.Operations = []string{"read", "create"} },
			body: `{"op":"update","key":{"id":` + pid + `},"children":{"fields":{"update":[{"id":"a","name":"b"}]}}}`, status: 400, code: "not_exposed", column: "fields"},
		{name: "a child model that is not exposed", mutate: func(p, _ *proxy.AppMCPModel) { p.Children[0].Table = "elsewhere" },
			body: `{"op":"create","children":{"fields":{"create":[{"name":"a"}]}}}`, status: 400, code: "not_exposed", column: "fields"},
		{name: "a call with no children", body: `{"op":"create","record":{"name":"x"}}`, status: 400, code: "invalid_body"},
		{name: "a call with only empty lists", body: `{"op":"create","children":{"fields":{"create":[]}}}`, status: 400, code: "invalid_body"},
		{name: "a create that updates or deletes", body: `{"op":"create","children":{"fields":{"delete":[{"id":"a"}]}}}`, status: 400, code: "invalid_body"},
		{name: "a create that sends a key", body: `{"op":"create","key":{"id":` + pid + `},"children":{"fields":{"create":[{"name":"a"}]}}}`, status: 400, code: "invalid_body"},
		{name: "an update with no key", body: `{"op":"update","children":{"fields":{"create":[{"name":"a"}]}}}`, status: 400, code: "invalid_body"},
		{name: "an update with an extra key column", body: `{"op":"update","key":{"id":` + pid + `,"name":"x"},"children":{"fields":{"create":[{"name":"a"}]}}}`, status: 400, code: "invalid_body"},
		{name: "an op that is neither", body: `{"op":"delete","key":{"id":` + pid + `},"children":{"fields":{"create":[{"name":"a"}]}}}`, status: 400, code: "invalid_body"},
		{name: "a field of the body that is unknown", body: `{"op":"create","children":{"fields":{"create":[{"name":"a"}]}},"extra":1}`, status: 400, code: "invalid_body"},
		{name: "an op of a relation that is unknown", body: `{"op":"create","children":{"fields":{"upsert":[{"name":"a"}]}}}`, status: 400, code: "invalid_body"},
		{name: "a body that is not json", body: `[`, status: 400, code: "invalid_body"},
		{name: "an empty body", body: ``, status: 400, code: "invalid_body"},
		{name: "an update of a parent with no key", mutate: func(p, _ *proxy.AppMCPModel) { p.Key = nil },
			body: `{"op":"update","key":{"id":` + pid + `},"children":{"fields":{"create":[{"name":"a"}]}}}`, status: 400, code: "invalid_body"},
		{name: "an update of a relation linked by a column outside the parent's key", mutate: func(p, _ *proxy.AppMCPModel) { p.Children[0].References = []string{"name"} },
			body: `{"op":"update","key":{"id":` + pid + `},"children":{"fields":{"create":[{"name":"a"}]}}}`, status: 400, code: "not_exposed", column: "fields"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := nestedAppMCP(tc.mutate)
			if tc.app != nil {
				tc.app(app)
			}
			scopes := tc.scopes
			if scopes == "" {
				scopes = rw
			}
			_, ref := nestedRead(t, app, "interface", tc.body, scopes)
			if ref == nil || ref.status != tc.status || ref.code != tc.code || ref.column != tc.column {
				t.Fatalf("refusal = %+v, want %d %s column %q", ref, tc.status, tc.code, tc.column)
			}
		})
	}
}

func TestANestedCallToATableThatIsNotExposedIsRefused(t *testing.T) {
	_, ref := nestedRead(t, nestedAppMCP(nil), "secrets", `{"op":"create","children":{"fields":{"create":[{"name":"a"}]}}}`, rw)
	if ref == nil || ref.status != 403 || ref.code != "not_exposed" {
		t.Errorf("refusal = %+v, want 403 not_exposed", ref)
	}
}

// A relation that names no schema finds its child in the schema the request is served from.
func TestARelationWithNoSchemaUsesTheRequestsSchema(t *testing.T) {
	app := nestedAppMCP(func(p, _ *proxy.AppMCPModel) { p.Children[0].Schema = "" })
	call, ref := nestedRead(t, app, "interface", `{"op":"create","children":{"fields":{"create":[{"name":"a"}]}}}`, rw)
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	if len(call.rels) != 1 || call.rels[0].model.Model != "InterfaceField" {
		t.Errorf("relations = %+v, want fields resolved to InterfaceField", call.rels)
	}
}

func readOK(t *testing.T, body string) *nestedCall {
	t.Helper()
	call, ref := nestedRead(t, nestedAppMCP(nil), "interface", body, rw)
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	return call
}

// The rows of a call are checked as a write to the model: unknown, unwritable and foreign key fields are refused.
func TestNestedRowsAreCheckedAsAWriteToTheirModel(t *testing.T) {
	up := `{"op":"update","key":{"id":` + pid + `},"children":{"fields":`
	for _, tc := range []struct {
		name, body, column string
		code               string
	}{
		{"an unknown field of the parent", `{"op":"create","record":{"secret":1},"children":{"fields":{"create":[{"name":"a"}]}}}`, "secret", "not_exposed"},
		{"an unwritable field of the parent", `{"op":"create","record":{"id":"x"},"children":{"fields":{"create":[{"name":"a"}]}}}`, "id", "not_exposed"},
		{"an unknown field of a child", `{"op":"create","children":{"fields":{"create":[{"nope":1}]}}}`, "nope", "not_exposed"},
		{"an unwritable field of a created child", `{"op":"create","children":{"fields":{"create":[{"id":"x"}]}}}`, "id", "not_exposed"},
		{"T7 the foreign key in a created child", `{"op":"create","children":{"fields":{"create":[{"interface_id":` + pid + `}]}}}`, "interface_id", "not_exposed"},
		{"the foreign key in an updated child", up + `{"update":[{"id":"a","interface_id":` + pid + `}]}}}`, "interface_id", "not_exposed"},
		{"the foreign key in a deleted child", up + `{"delete":[{"id":"a","interface_id":` + pid + `}]}}}`, "interface_id", "not_exposed"},
		{"an unknown field of an updated child", up + `{"update":[{"id":"a","nope":1}]}}}`, "nope", "not_exposed"},
		{"an update that changes nothing", up + `{"update":[{"id":"a"}]}}}`, "", "invalid_body"},
		{"an update with no key", up + `{"update":[{"name":"a"}]}}}`, "", "invalid_body"},
		{"a key that is not a scalar", up + `{"delete":[{"id":{"a":1}}]}}}`, "", "invalid_body"},
		{"a delete that carries a field", up + `{"delete":[{"id":"a","name":"x"}]}}}`, "", "invalid_body"},
		{"a null row", `{"op":"create","children":{"fields":{"create":[null]}}}`, "", "invalid_body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call, ref := nestedRead(t, nestedAppMCP(nil), "interface", tc.body, rw)
			if ref == nil {
				ref, _ = call.check()
			}
			if ref == nil || ref.status != 400 || ref.code != tc.code || ref.column != tc.column {
				t.Fatalf("refusal = %+v, want 400 %s column %q", ref, tc.code, tc.column)
			}
		})
	}
}

func TestNestedCapsAreRefusedBeforeAnyHookWithThePathAndTheMax(t *testing.T) {
	for _, tc := range []struct {
		name, body, path string
		max              int
	}{
		{"T12 a relation over its max", `{"op":"create","children":{"fields":{"create":` + fieldRows(6) + `}}}`, "fields", 5},
		{"T12 a relation over its max across the lists", `{"op":"update","key":{"id":` + pid + `},"children":{"fields":{"create":` + fieldRows(3) +
			`,"delete":[{"id":"a"},{"id":"b"},{"id":"c"}]}}}`, "fields", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := readOK(t, tc.body).check()
			if ref != nil || err == nil || err.Status != 400 || err.Code != txwrite.CodeTooMany || err.Path != tc.path || err.Max != tc.max {
				t.Fatalf("check = %+v %+v, want 400 too_many at %q max %d", ref, err, tc.path, tc.max)
			}
		})
	}
}

// 51 rows in all, the parent included, is over the line even when no relation is over its own max.
func TestNestedCallsAreCappedAt50RowsParentIncluded(t *testing.T) {
	app := nestedAppMCP(func(p, _ *proxy.AppMCPModel) { p.Children[0].Max = 0 })
	for n, over := range map[int]bool{49: false, 50: true} {
		call, ref := nestedRead(t, app, "interface", `{"op":"create","children":{"fields":{"create":`+fieldRows(n)+`}}}`, rw)
		if ref != nil {
			t.Fatalf("%d rows refused: %+v", n, ref)
		}
		_, err := call.check()
		if over != (err != nil) || (err != nil && (err.Code != txwrite.CodeTooMany || err.Path != "" || err.Max != 50)) {
			t.Errorf("%d child rows: %+v, want over=%v with too_many, empty path, max 50", n, err, over)
		}
	}
}

func TestAChildKeyMayAppearOnceAcrossUpdateAndDelete(t *testing.T) {
	up := `{"op":"update","key":{"id":` + pid + `},"children":{"fields":`
	for _, tc := range []struct{ name, body, path string }{
		{"T13 in update and delete", up + `{"update":[{"id":"a","name":"x"}],"delete":[{"id":"b"},{"id":"a"}]}}}`, "fields.delete[1]"},
		{"twice in update", up + `{"update":[{"id":"a","name":"x"},{"id":"a","name":"y"}]}}}`, "fields.update[1]"},
		{"twice in delete", up + `{"delete":[{"id":"a"},{"id":"a"}]}}}`, "fields.delete[1]"},
		{"as a number and as text", up + `{"update":[{"id":1,"name":"x"}],"delete":[{"id":"1"}]}}}`, "fields.delete[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := readOK(t, tc.body).check()
			if ref != nil || err == nil || err.Status != 400 || err.Code != txwrite.CodeDuplicateKey || err.Path != tc.path {
				t.Fatalf("check = %+v %+v, want 400 duplicate_key at %s", ref, err, tc.path)
			}
		})
	}
	ref, err := readOK(t, up+`{"update":[{"id":"a","name":"x"}],"delete":[{"id":"b"}]}}}`).check()
	if ref != nil || err != nil {
		t.Errorf("distinct keys: %+v %+v, want none", ref, err)
	}
}

// tablesFor are the call's tables with the columns the catalog would give.
func tablesFor() nestedTables {
	return nestedTables{
		parent: txwrite.Table{Schema: "public", Name: "interface", Key: []string{"id"}, Columns: map[string]string{"id": "uuid", "name": "text"}},
		children: map[string]txwrite.Table{"fields": {Schema: "public", Name: "interface_field", Key: []string{"id"},
			Columns: map[string]string{"id": "uuid", "interface_id": "uuid", "name": "text", "type": "text"}}},
	}
}

func TestACreateIsAParentInsertThenChildInsertsTakingTheKeyFromIt(t *testing.T) {
	built := readOK(t, `{"op":"create","record":{"name":"Invoice"},"children":{"fields":{"create":[{"name":"a"},{"name":"b","type":"text"}]}}}`).build(tablesFor())
	if built.plan.Guard != nil || len(built.plan.Steps) != 2 {
		t.Fatalf("plan = %+v, want no guard and 2 steps", built.plan)
	}
	parent, kids := built.plan.Steps[0], built.plan.Steps[1]
	if parent.Op != txwrite.OpInsert || parent.Table.Name != "interface" || string(parent.Rows[0].Fields["name"]) != `"Invoice"` {
		t.Errorf("parent step = %+v", parent)
	}
	if kids.Op != txwrite.OpInsert || kids.Table.Name != "interface_field" || len(kids.Rows) != 2 {
		t.Fatalf("children step = %+v", kids)
	}
	for i, row := range kids.Rows {
		want := txwrite.Ref{Step: 0, Row: 0, Column: "id"}
		if row.From["interface_id"] != want || row.Path != nestedPath("fields", "create", i) || row.Index != i {
			t.Errorf("row %d = %+v, want the foreign key from the parent's id at fields.create[%d]", i, row, i)
		}
		if _, set := row.Fields["interface_id"]; set {
			t.Errorf("row %d carries the foreign key itself: %v", i, row.Fields)
		}
	}
}

func TestAnUpdateLocksTheParentThenDeletesUpdatesAndInserts(t *testing.T) {
	built := readOK(t, `{"op":"update","key":{"id":`+pid+`},"record":{"name":"v2"},"children":{"fields":{
		"create":[{"name":"n"}],"update":[{"id":"u1","name":"x"}],"delete":[{"id":"d1"},{"id":"d2"}]}}}`).build(tablesFor())
	if built.plan.Guard == nil {
		t.Fatal("an update has no lock guard on the parent")
	}
	ops := []txwrite.Op{txwrite.OpUpdate, txwrite.OpDelete, txwrite.OpUpdate, txwrite.OpInsert}
	tables := []string{"interface", "interface_field", "interface_field", "interface_field"}
	kinds := []string{parentKind, "deleted", "updated", "created"}
	if len(built.plan.Steps) != 4 {
		t.Fatalf("%d steps, want 4", len(built.plan.Steps))
	}
	for i, s := range built.plan.Steps {
		if s.Op != ops[i] || s.Table.Name != tables[i] || built.roles[i].kind != kinds[i] {
			t.Errorf("step %d = %s %s as %s, want %s %s as %s", i, s.Op, s.Table.Name, built.roles[i].kind, ops[i], tables[i], kinds[i])
		}
	}
	checkNestedMatches(t, built)
}

// Every child statement matches the child's key and its foreign key, and the insert writes the foreign key itself.
func checkNestedMatches(t *testing.T, built nestedPlan) {
	t.Helper()
	steps := built.plan.Steps
	if m := steps[0].Rows[0].Match; len(m) != 1 || m["id"] != "6f1c0000-0000-0000-0000-000000000001" {
		t.Errorf("parent match = %v, want its key", m)
	}
	del, upd, ins := steps[1].Rows, steps[2].Rows, steps[3].Rows
	if len(del) != 2 || del[1].Path != "fields.delete[1]" || del[1].Match["id"] != "d2" || del[1].Match["interface_id"] != "6f1c0000-0000-0000-0000-000000000001" || len(del[1].Fields) != 0 {
		t.Errorf("delete rows = %+v", del)
	}
	if upd[0].Path != "fields.update[0]" || upd[0].Match["id"] != "u1" || upd[0].Match["interface_id"] != "6f1c0000-0000-0000-0000-000000000001" ||
		len(upd[0].Fields) != 1 || string(upd[0].Fields["name"]) != `"x"` {
		t.Errorf("update row = %+v, want the key and foreign key matched and only name written", upd[0])
	}
	if ins[0].Path != "fields.create[0]" || string(ins[0].Fields["interface_id"]) != pid || len(ins[0].From) != 0 {
		t.Errorf("insert row = %+v, want the foreign key written, no From", ins[0])
	}
}

func TestAnUpdateWithNoParentFieldsWritesNoParentRow(t *testing.T) {
	built := readOK(t, `{"op":"update","key":{"id":`+pid+`},"children":{"fields":{"delete":[{"id":"d1"}]}}}`).build(tablesFor())
	if built.plan.Guard == nil || len(built.plan.Steps) != 1 || built.plan.Steps[0].Op != txwrite.OpDelete {
		t.Errorf("plan = %+v, want the guard and one delete step", built.plan)
	}
}

func TestTheAnswerIsTheRecordAndTheChildrenByKind(t *testing.T) {
	call := readOK(t, `{"op":"update","key":{"id":`+pid+`},"record":{"name":"v2"},"children":{"fields":{
		"create":[{"name":"n"}],"update":[{"id":"u1","name":"x"}],"delete":[{"id":"d1"}]}}}`)
	built := call.build(tablesFor())
	written := []txwrite.Written{
		{Step: 0, Record: json.RawMessage(`{"id":"p","name":"v2"}`)},
		{Step: 1, Record: json.RawMessage(`{"id":"d1"}`)},
		{Step: 2, Record: json.RawMessage(`{"id":"u1","name":"x"}`)},
		{Step: 3, Record: json.RawMessage(`{"id":"n1","name":"n"}`)},
	}
	raw, _ := json.Marshal(call.answer(built.roles, written))
	want := `{"record":{"id":"p","name":"v2"},"children":{"fields":{"created":[{"id":"n1","name":"n"}],"updated":[{"id":"u1","name":"x"}],"deleted":[{"id":"d1"}]}}}`
	if string(raw) != want {
		t.Errorf("answer = %s\nwant     %s", raw, want)
	}
	noParent := readOK(t, `{"op":"update","key":{"id":`+pid+`},"children":{"fields":{"delete":[{"id":"d1"}]}}}`)
	raw, _ = json.Marshal(noParent.answer(noParent.build(tablesFor()).roles, []txwrite.Written{{Step: 0, Record: json.RawMessage(`{"id":"d1"}`)}}))
	if strings.Contains(string(raw), `"record"`) || !strings.Contains(string(raw), `"created":[]`) {
		t.Errorf("answer with no parent change = %s, want no record and empty lists", raw)
	}
}

func TestTheModelsAnswerDropsChildrenWhereTheyCannotRun(t *testing.T) {
	models := nestedAppMCP(func(p, _ *proxy.AppMCPModel) { p.Versions = true }).Models
	models[1].Children = []proxy.AppMCPChild{{Field: "x"}}
	on := withBulkOnlyWhereItRuns(models, true)
	if len(on[0].Children) != 1 || len(on[1].Children) != 1 {
		t.Errorf("with a transaction path the children are kept, even on a versioned model: %v", on)
	}
	off := withBulkOnlyWhereItRuns(models, false)
	if off[0].Children != nil || off[1].Children != nil || len(models[0].Children) != 1 {
		t.Errorf("without one the children are dropped and the manifest is not written to: %+v", off)
	}
	models[0].Drafts = true
	if got := withBulkOnlyWhereItRuns(models, true); got[0].Children != nil || len(got[1].Children) != 1 {
		t.Errorf("a drafts parent keeps no children: %+v", got[0])
	}
}

func TestANestedErrorSaysWhichRowItBlames(t *testing.T) {
	for _, tc := range []struct {
		err  *txwrite.Error
		want map[string]any
	}{
		{&txwrite.Error{Status: 403, Code: txwrite.CodeForbidden, Path: "fields.create[2]"}, map[string]any{"error": "forbidden", "path": "fields.create[2]"}},
		{&txwrite.Error{Status: 403, Code: txwrite.CodeForbidden}, map[string]any{"error": "forbidden", "path": ""}},
		{&txwrite.Error{Status: 404, Code: txwrite.CodeNotFound, Path: "fields.update[0]"}, map[string]any{"error": "not_found", "path": "fields.update[0]"}},
		{&txwrite.Error{Status: 400, Code: txwrite.CodeTooMany, Path: "fields", Max: 50}, map[string]any{"error": "too_many", "path": "fields", "max": float64(50)}},
		{&txwrite.Error{Status: 502, Code: txwrite.CodeHookInvalid, Path: "fields.create[0]"}, map[string]any{"error": "hook_invalid", "path": "fields.create[0]"}},
	} {
		rec := &recorderWriter{header: http.Header{}}
		writeTxError(rec, tc.err, true)
		got := map[string]any{}
		_ = json.Unmarshal(rec.body, &got)
		if rec.status != tc.err.Status || !sameJSON(got, tc.want) {
			t.Errorf("%s: %d %v, want %d %v", tc.err.Code, rec.status, got, tc.err.Status, tc.want)
		}
	}
}

// Every child written under an existing parent pins the foreign key, so a before hook cannot move it.
func TestNestedChildRowsPinTheirForeignKeyOnAnUpdate(t *testing.T) {
	r := nestedRelation{
		link: proxy.AppMCPChild{ForeignKey: []string{"interface_id"}, References: []string{"id"}},
		lists: nestedLists{
			Create: []map[string]json.RawMessage{{"name": json.RawMessage(`"a"`)}},
			Update: []map[string]json.RawMessage{{"id": json.RawMessage(`"f1"`), "name": json.RawMessage(`"b"`)}},
		},
		model:   proxy.AppMCPModel{Key: []string{"id"}},
		keyCols: []string{"id"},
	}
	parentText := map[string]string{"id": "p1"}
	parentKey := map[string]json.RawMessage{"id": json.RawMessage(`"p1"`)}
	want := map[string]string{"interface_id": "p1"}
	if got := r.insertRows(parentKey, parentText)[0].Pinned; !maps.Equal(got, want) {
		t.Errorf("insert pinned %v, want %v", got, want)
	}
	if got := r.updateRows(parentText)[0].Pinned; !maps.Equal(got, want) {
		t.Errorf("update pinned %v, want %v", got, want)
	}
	if got := r.insertRows(nil, nil)[0].Pinned; got != nil {
		t.Errorf("a create pinned %v, want none (the foreign key is filled from the parent's row)", got)
	}
}
