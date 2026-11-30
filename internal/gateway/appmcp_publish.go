package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/supatype/server/internal/proxy"
)

// Publishing a saved draft is the one rpc the app MCP may call (Phase-15.6 decision A14). It is an
// update of the live row made by a function that runs as the caller, so the schema's own rules still
// decide who may publish what; this check only decides that the model offers it. The model's hooks and
// validators run on it in the data API's hook middleware, which is why this is safe to open at all:
// without that, a publish would skip them (internal/modelhooks, publish.go).

const (
	// publishRESTPath is the one rpc path admitted.
	publishRESTPath = "/rest/v1/rpc/publish"
	// publishProfile is the schema the publish function lives in.
	publishProfile = "supatype"
	// publishOp is the operation the manifest names for it.
	publishOp = "publish"
)

// publishArgs are the arguments the function takes, and the only keys a call may carry. Anything else
// is refused, so a call the gateway judged is the call the function runs.
var publishArgs = map[string]bool{"model_table": true, "record_id": true, "version": true, "locales": true}

// isPublishPath reports whether r names the publish rpc. A path that only decodes to it is not it:
// the same rule as restTable, since a parser that read an escape differently would be a way around.
func isPublishPath(r *http.Request) bool {
	return r.URL.Path == publishRESTPath && !strings.ContainsAny(r.URL.EscapedPath(), `%\`)
}

// checkAppPublish judges a call to the publish rpc: a POST with the supatype profile, exactly the
// function's arguments, for a model that is exposed with versions and publish, and the write scope.
func checkAppPublish(r *http.Request, app *proxy.AppMCP, schema string, scopes []string) (*dataCall, *appRefusal) {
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
	table, ok := publishTable(raw)
	if !ok {
		return nil, invalidBody()
	}
	model, ok := app.ModelForTable(schema, table)
	if !ok || !model.Versions || !app.Allows(model, publishOp) {
		return nil, notExposed(http.StatusForbidden, "")
	}
	if !slices.Contains(scopes, scopeWrite) {
		return nil, &appRefusal{status: http.StatusForbidden, code: "insufficient_scope", scope: scopeWrite}
	}
	return &dataCall{body: raw}, nil
}

// publishTable is the model_table of a well-formed publish body, and false for anything else: not an
// object, a key the function does not take, or an argument of the wrong kind.
func publishTable(raw []byte) (string, bool) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil || args == nil {
		return "", false
	}
	for key := range args {
		if !publishArgs[key] {
			return "", false
		}
	}
	var table, record string
	var version *int
	var locales []string
	if json.Unmarshal(args["model_table"], &table) != nil || table == "" ||
		json.Unmarshal(args["record_id"], &record) != nil || record == "" ||
		!optional(args, "version", &version) || !optional(args, "locales", &locales) {
		return "", false
	}
	return table, true
}

// optional decodes args[key] into out when the key is present, and reports whether it was well formed.
func optional(args map[string]json.RawMessage, key string, out any) bool {
	v, present := args[key]
	return !present || json.Unmarshal(v, out) == nil
}
