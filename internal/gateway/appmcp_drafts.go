package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/supatype/server/internal/proxy"
)

// A model that keeps drafts is written through two functions in the supatype schema, because the
// engine refuses a direct write to its live row. They are the only rpcs besides publish the app MCP
// may call. Each is a write by the caller, so the check is the one a plain create or update gets: the
// model offers the operation, the scope is write, and every column of the data is a writable field.

const (
	createRecordPath = "/rest/v1/rpc/create_record"
	createDraftPath  = "/rest/v1/rpc/create_draft"
)

// draftFn is what the gateway knows of one drafts function: the operation it stands for and the
// arguments it takes. Anything else in a call is refused, so the call judged is the call that runs.
type draftFn struct {
	op   string
	args map[string]bool
}

var draftFns = map[string]draftFn{
	createRecordPath: {op: "create", args: map[string]bool{"model_table": true, "data": true}},
	createDraftPath:  {op: "update", args: map[string]bool{"model_table": true, "record_id": true, "data": true}},
}

// draftFnFor is the drafts function r names. The escape rule is the publish one: a path that only
// decodes to a function is not it.
func draftFnFor(r *http.Request) (draftFn, bool) {
	fn, ok := draftFns[r.URL.Path]
	return fn, ok && !strings.ContainsAny(r.URL.EscapedPath(), `%\`)
}

// checkAppDraft judges a call to create_record or create_draft: a POST with the supatype profile,
// exactly the function's arguments, for an exposed model that keeps drafts and offers the operation,
// the write scope, and data that holds only writable fields.
func checkAppDraft(r *http.Request, fn draftFn, app *proxy.AppMCP, schema string, scopes []string) (*dataCall, *appRefusal) {
	if r.Method != http.MethodPost {
		return nil, notExposed(http.StatusForbidden, "")
	}
	if strings.TrimSpace(r.Header.Get("Content-Profile")) != publishProfile {
		return nil, notExposed(http.StatusBadRequest, "")
	}
	if r.URL.RawQuery != "" {
		return nil, invalidQuery()
	}
	if _, ref := checkPlanAndPrefer(r); ref != nil {
		return nil, ref
	}
	raw, ref := readAppBody(r)
	if ref != nil {
		return nil, ref
	}
	table, data, ok := draftArgs(raw, fn)
	if !ok {
		return nil, invalidBody()
	}
	model, ok := app.ModelForTable(schema, table)
	if !ok || !model.Drafts || !app.Allows(model, fn.op) {
		return nil, notExposed(http.StatusForbidden, "")
	}
	if !slices.Contains(scopes, scopeWrite) {
		return nil, &appRefusal{status: http.StatusForbidden, code: "insufficient_scope", scope: scopeWrite}
	}
	if ref := refuseUnwritable(model, data); ref != nil {
		return nil, ref
	}
	return &dataCall{body: raw}, nil
}

// draftArgs is the model_table and the data object of a well-formed body for fn, and false for
// anything else: not an object, a key the function does not take, an empty table or record id, or
// data that is not an object. create_draft must also carry a record_id.
func draftArgs(raw []byte, fn draftFn) (table string, data map[string]json.RawMessage, ok bool) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil || args == nil {
		return "", nil, false
	}
	for key := range args {
		if !fn.args[key] {
			return "", nil, false
		}
	}
	var record string
	if json.Unmarshal(args["model_table"], &table) != nil || table == "" ||
		json.Unmarshal(args["data"], &data) != nil || data == nil {
		return "", nil, false
	}
	if fn.args["record_id"] && (json.Unmarshal(args["record_id"], &record) != nil || record == "") {
		return "", nil, false
	}
	return table, data, true
}
