package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

// noSQLPool fails the test if the transaction path asks for a connection: a call refused before SQL.
type noSQLPool struct{ t *testing.T }

func (p noSQLPool) Acquire(context.Context) (*pgxpool.Conn, error) {
	p.t.Helper()
	p.t.Error("a connection was acquired: the call should have been refused before any SQL")
	return nil, errors.New("must not be called")
}

// bulkManifest is a project whose Task has an upsert key, plus the models a bulk call must refuse.
func bulkManifest(schema string) *proxy.RouteManifest {
	task := func(model, table string, mutate func(*proxy.AppMCPModel)) proxy.AppMCPModel {
		m := proxy.AppMCPModel{
			Model: model, Schema: schema, Table: table, ToolPrefix: table, Operations: []string{"read", "create", "update"},
			Key: []string{"id"}, UpsertKey: "external_id",
			Fields: []proxy.AppMCPField{
				{Name: "id", Type: "uuid", Readable: true},
				{Name: "external_id", Type: "text", Readable: true, Writable: true, Required: true},
				{Name: "title", Type: "text", Readable: true, Writable: true},
				{Name: "status", Type: "text", Readable: true, Writable: true},
				{Name: "created_at", Type: "timestamptz", Readable: true},
			},
		}
		mutate(&m)
		return m
	}
	return &proxy.RouteManifest{
		Schema:   schema,
		Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceFunctions: true, proxy.ServiceRealtime: true}),
		MCPApp: &proxy.AppMCP{
			Enabled: true, Name: "Acme",
			Models: []proxy.AppMCPModel{
				task("Task", "task", func(*proxy.AppMCPModel) {}),
				task("Plain", "plain", func(m *proxy.AppMCPModel) { m.UpsertKey = "" }),
				task("ReadCreate", "readcreate", func(m *proxy.AppMCPModel) { m.Operations = []string{"read", "create"} }),
				task("Drafty", "drafty", func(m *proxy.AppMCPModel) { m.Versions = true }),
			},
		},
	}
}

func withTx(ex *txwrite.Executor) DepsOption { return func(d *Deps) { d.TxWrite = ex } }

func bulkRig(t *testing.T, ex *txwrite.Executor) *appRig {
	t.Helper()
	return newAppRigWith(t, bulkManifest("public"), withTx(ex))
}

func bulkCall(t *testing.T, a *appRig, table, body, scope string) (int, http.Header, map[string]any) {
	t.Helper()
	token := signApp(t, appClaims(withScope(scope)))
	rec := a.do(http.MethodPost, "/app-mcp/bulk/"+table, proven(token, testMCPKey, body))
	return rec.Code, rec.Header(), bodyOf(rec.Body.Bytes())
}

func bulkRecords(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = `{"external_id":"k` + strings.Repeat("x", i) + `"}`
	}
	return `{"records":[` + strings.Join(parts, ",") + `]}`
}

// Every refusal that needs no SQL is answered before the transaction path is touched (spec 8.1).
func TestBulkRefusesBeforeAnySQL(t *testing.T) {
	a := bulkRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}))
	one := `{"records":[{"external_id":"a","title":"x"}]}`
	for _, tc := range []struct {
		name, table, body, scope string
		status                   int
		code, column             string
	}{
		{"a table that is not exposed", "secrets", one, "mcp:read mcp:write", 403, "not_exposed", ""},
		{"a model with no upsert key", "plain", one, "mcp:read mcp:write", 403, "not_exposed", ""},
		{"a model that cannot update", "readcreate", one, "mcp:read mcp:write", 403, "not_exposed", ""},
		{"T14: a manifest that carries an upsert key on a versioned model", "drafty", one, "mcp:read mcp:write", 400, "not_exposed", ""},
		{"a read only token", "task", one, "mcp:read", 403, "insufficient_scope", ""},
		{"no records", "task", `{"records":[]}`, "mcp:read mcp:write", 400, "invalid_body", ""},
		{"51 records", "task", bulkRecords(51), "mcp:read mcp:write", 400, "invalid_body", ""},
		{"not an object", "task", `{"records":["a"]}`, "mcp:read mcp:write", 400, "invalid_body", ""},
		{"a null record", "task", `{"records":[null]}`, "mcp:read mcp:write", 400, "invalid_body", ""},
		{"an extra field in the body", "task", `{"records":[{"external_id":"a"}],"upsert":true}`, "mcp:read mcp:write", 400, "invalid_body", ""},
		{"a body that is not json", "task", `[`, "mcp:read mcp:write", 400, "invalid_body", ""},
		{"a field that is not exposed", "task", `{"records":[{"external_id":"a","secret":"x"}]}`, "mcp:read mcp:write", 400, "not_exposed", "secret"},
		{"a field that is not writable", "task", `{"records":[{"external_id":"a","created_at":"x"}]}`, "mcp:read mcp:write", 400, "not_exposed", "created_at"},
		{"a record with no upsert key", "task", `{"records":[{"title":"x"}]}`, "mcp:read mcp:write", 400, "invalid_body", ""},
		{"duplicate keys", "task", `{"records":[{"external_id":"a"},{"external_id":"a"}]}`, "mcp:read mcp:write", 400, "duplicate_key", ""},
		{"keys that are the same as numbers and text", "task", `{"records":[{"external_id":1},{"external_id":"1"}]}`, "mcp:read mcp:write", 400, "duplicate_key", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, _, body := bulkCall(t, a, tc.table, tc.body, tc.scope)
			if status != tc.status || body["error"] != tc.code {
				t.Fatalf("answer %d %v, want %d %s", status, body, tc.status, tc.code)
			}
			if tc.column != "" && body["column"] != tc.column {
				t.Errorf("column = %v, want %s", body["column"], tc.column)
			}
		})
	}
}

// A switched-off create or update takes the bulk route away with it, as it does the tools.
func TestBulkFollowsTheRuntimeSwitch(t *testing.T) {
	for _, off := range []string{"create", "update"} {
		m := bulkManifest("public")
		m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{"Task": {Operations: []string{off}}}
		a := newAppRigWith(t, m, withTx(txwrite.New(txwrite.Config{Pool: noSQLPool{t}})))
		status, _, body := bulkCall(t, a, "task", `{"records":[{"external_id":"a"}]}`, "mcp:read mcp:write")
		if status != 403 || body["error"] != "not_exposed" {
			t.Errorf("with %s off: %d %v, want 403 not_exposed", off, status, body)
		}
	}
}

func TestBulkAnswers503WhenThereIsNoTransactionPath(t *testing.T) {
	a := bulkRig(t, txwrite.New(txwrite.Config{}))
	status, _, body := bulkCall(t, a, "task", `{"records":[{"external_id":"a"}]}`, "mcp:read mcp:write")
	if status != http.StatusServiceUnavailable || body["error"] != txwrite.CodeUnavailable {
		t.Fatalf("answer %d %v, want 503 tx_path_unavailable", status, body)
	}
}

func TestBulkNeedsTheMCPsProofAndTheAppToBeOn(t *testing.T) {
	a := bulkRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}))
	token := signApp(t, appClaims())
	if rec := a.do(http.MethodPost, "/app-mcp/bulk/task", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
	}); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Errorf("no proof: %d, want a refusal", rec.Code)
	}
	if rec := a.do(http.MethodGet, "/app-mcp/bulk/task", proven(token, testMCPKey, "")); rec.Code == http.StatusOK {
		t.Errorf("GET on the bulk route was answered")
	}
	off := newAppRigWith(t, &proxy.RouteManifest{Schema: "public"}, withTx(txwrite.New(txwrite.Config{Pool: noSQLPool{t}})))
	status, _, body := bulkCall(t, off, "task", `{"records":[{"external_id":"a"}]}`, "mcp:read mcp:write")
	if status != http.StatusNotFound || body["error"] != "app_mcp_off" {
		t.Errorf("app off: %d %v, want 404 app_mcp_off", status, body)
	}
}

// The audience guard admits an app token on the bulk route for one plain table name and nothing else.
func TestTheGuardAdmitsOnlyABulkRouteOfOneTable(t *testing.T) {
	for path, want := range map[string]bool{
		"/app-mcp/bulk/task":     true,
		"/app-mcp/bulk/":         false,
		"/app-mcp/bulk":          false,
		"/app-mcp/bulk/a/b":      false,
		"/app-mcp/bulk/../x":     false,
		"/app-mcp/bulk/task.v2":  false,
		"/app-mcp/bulkx/task":    false,
		"/app-mcp/bulk/a\\b":     false,
		"/app-mcp/auth/key/task": false,
	} {
		if got := isAppMCPRoute(http.MethodPost, path); got != want {
			t.Errorf("isAppMCPRoute(POST %q) = %v, want %v", path, got, want)
		}
	}
	if isAppMCPRoute(http.MethodGet, "/app-mcp/bulk/task") {
		t.Error("a GET is not a bulk write")
	}
}

func TestTxErrorsAreAnsweredAsDesign37Lists(t *testing.T) {
	for _, tc := range []struct {
		err    *txwrite.Error
		status int
		want   map[string]any
		retry  string
	}{
		{&txwrite.Error{Status: 409, Code: txwrite.CodeConflict, Key: "k", Constraint: "title_once"}, 409,
			map[string]any{"error": "conflict", "key": "k", "constraint": "title_once"}, ""},
		{&txwrite.Error{Status: 503, Code: txwrite.CodeBusy, RetryAfter: 1}, 503, map[string]any{"error": "busy"}, "1"},
		{&txwrite.Error{Status: 422, Code: txwrite.CodeValidation, Key: "k", Field: "title", Message: "too short"}, 422,
			map[string]any{"error": "too short", "field": "title", "message": "too short", "key": "k"}, ""},
		{&txwrite.Error{Status: 409, Code: txwrite.CodeRefused, Key: "k", Body: []byte(`{"why":"dup"}`)}, 409,
			map[string]any{"error": "refused", "key": "k", "body": map[string]any{"why": "dup"}}, ""},
		{&txwrite.Error{Status: 400, Code: txwrite.CodeInvalidRecord, Key: "k", Message: "null value in column"}, 400,
			map[string]any{"error": "invalid_record", "key": "k", "message": "null value in column"}, ""},
	} {
		rec := &recorderWriter{header: http.Header{}}
		writeTxError(rec, tc.err, false)
		got := bodyOf(rec.body)
		if rec.status != tc.status || rec.header.Get("Retry-After") != tc.retry || !sameJSON(got, tc.want) {
			t.Errorf("%s: %d %v retry %q, want %d %v", tc.err.Code, rec.status, got, rec.header.Get("Retry-After"), tc.status, tc.want)
		}
	}
	rec := &recorderWriter{header: http.Header{}}
	writeTxError(rec, errors.New("boom: secret detail"), false)
	if rec.status != 500 || strings.Contains(string(rec.body), "secret") {
		t.Errorf("an unknown error: %d %s, want a bare 500", rec.status, rec.body)
	}
}

type recorderWriter struct {
	header http.Header
	status int
	body   []byte
}

func (r *recorderWriter) Header() http.Header { return r.header }
func (r *recorderWriter) WriteHeader(s int)   { r.status = s }
func (r *recorderWriter) Write(b []byte) (int, error) {
	r.body = append(r.body, b...)
	return len(b), nil
}

func sameJSON(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range b {
		switch want := v.(type) {
		case map[string]any:
			got, ok := a[k].(map[string]any)
			if !ok || !sameJSON(got, want) {
				return false
			}
		default:
			if a[k] != v {
				return false
			}
		}
	}
	return true
}

// /app-mcp/models tells the MCP about an upsert key only where a bulk call can run: a server with no
// transaction path, and a model with drafts or versions, report none, so the MCP leaves _bulk out.
func TestModelsReportAnUpsertKeyOnlyWhereBulkRuns(t *testing.T) {
	keys := func(a *appRig) map[string]any {
		token := signApp(t, appClaims())
		rec := a.do(http.MethodGet, "/app-mcp/models", proven(token, testMCPKey, ""))
		out := map[string]any{}
		models, _ := bodyOf(rec.Body.Bytes())["models"].([]any)
		for _, m := range models {
			model, _ := m.(map[string]any)
			out[model["model"].(string)] = model["upsert_key"]
		}
		return out
	}
	on := keys(bulkRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}})))
	if on["Task"] != "external_id" || on["Drafty"] != nil || on["Plain"] != nil {
		t.Errorf("with a transaction path: %v, want the upsert key on Task only", on)
	}
	off := keys(bulkRig(t, txwrite.New(txwrite.Config{})))
	if off["Task"] != nil {
		t.Errorf("without a transaction path: %v, want no upsert key anywhere", off)
	}
}
