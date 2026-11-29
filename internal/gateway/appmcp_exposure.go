package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/supatype/server/internal/proxy"
)

// Exposure enforcement for the app MCP's data calls (Phase-15.6-App-MCP-Contract section 4, steps 1 to
// 3). The gateway reads what the developer declared in the route manifest and refuses everything
// else, so a bug in the MCP's own tool code cannot reach past it. The default is refusal: a table, a
// column or a query parameter is admitted only by being named in the manifest.

const (
	scopeRead  = "mcp:read"
	scopeWrite = "mcp:write"

	// maxAppBody bounds a write body the gateway reads to check its columns.
	maxAppBody = 1 << 20
)

// appRefusal is why an app MCP call is not forwarded.
type appRefusal struct {
	status int
	code   string
	// column names what was refused, when it was one column or one select item.
	column string
	// scope is the scope a step-up would need, when the refusal is insufficient_scope.
	scope string
	// message is a sentence for the caller, when there is one worth saying.
	message string
}

func notExposed(status int, column string) *appRefusal {
	return &appRefusal{status: status, code: "not_exposed", column: column}
}

func invalidBody() *appRefusal {
	return &appRefusal{status: http.StatusBadRequest, code: "invalid_body"}
}

func invalidQuery() *appRefusal {
	return &appRefusal{status: http.StatusBadRequest, code: "invalid_query"}
}

// dataCall is what to change on an app MCP call to /rest/v1 once the exposure check has passed.
type dataCall struct {
	// addSelect is the select to append when the call named no columns, empty for none.
	addSelect string
	// body is the write body to forward again, nil for none.
	body []byte
}

// operations maps a REST method to the operation the manifest names.
var operations = map[string]string{
	http.MethodGet:    "read",
	http.MethodHead:   "read",
	http.MethodPost:   "create",
	http.MethodPatch:  "update",
	http.MethodDelete: "delete",
}

// restTable is the one table a /rest/v1 path names. A path below a table, the API root and the rpc
// namespace are not tables. Any escape is refused: a table name never needs one, and a parser that
// resolved it differently from this one would be a way around the check.
func restTable(r *http.Request) (string, bool) {
	if strings.ContainsAny(r.URL.EscapedPath(), `%\`) {
		return "", false
	}
	table := strings.TrimPrefix(r.URL.Path, "/rest/v1/")
	if table == "" || table == "rpc" || strings.ContainsAny(table, "/.") {
		return "", false
	}
	return table, true
}

// checkAppData judges one call. It returns what to change before forwarding it, or why not to.
func checkAppData(r *http.Request, app *proxy.AppMCP, schema string, scopes []string) (*dataCall, *appRefusal) {
	if isPublishPath(r) {
		return checkAppPublish(r, app, schema, scopes)
	}
	table, ok := restTable(r)
	if !ok {
		return nil, notExposed(http.StatusForbidden, "")
	}
	model, ok := app.ModelForTable(schema, table)
	op, known := operations[r.Method]
	if !ok || !known || !app.Allows(model, op) {
		return nil, notExposed(http.StatusForbidden, "")
	}
	if op != "read" && !slices.Contains(scopes, scopeWrite) {
		return nil, &appRefusal{status: http.StatusForbidden, code: "insufficient_scope", scope: scopeWrite}
	}
	returns, ref := checkAppHeaders(r, schema)
	if ref != nil {
		return nil, ref
	}
	addSelect, ref := checkAppQuery(r.URL.RawQuery, model, op == "read" || returns)
	if ref != nil {
		return nil, ref
	}
	call := &dataCall{addSelect: addSelect}
	if op == "create" || op == "update" {
		if call.body, ref = checkAppBody(r, model, op == "create"); ref != nil {
			return nil, ref
		}
	}
	return call, nil
}

// checkAppHeaders refuses an upsert, a query plan and another schema. It reports whether the caller
// asked for the written row back, which makes a select necessary.
func checkAppHeaders(r *http.Request, schema string) (returnsRows bool, ref *appRefusal) {
	for _, profile := range []string{"Accept-Profile", "Content-Profile"} {
		if v := strings.TrimSpace(r.Header.Get(profile)); v != "" && v != schema {
			return false, notExposed(http.StatusBadRequest, "")
		}
	}
	return checkPlanAndPrefer(r)
}

// checkPlanAndPrefer refuses a query plan and an upsert, and reports whether the caller asked for the
// written row back.
func checkPlanAndPrefer(r *http.Request) (returnsRows bool, ref *appRefusal) {
	for _, accept := range r.Header.Values("Accept") {
		if strings.Contains(strings.ToLower(accept), "vnd.pgrst.plan") {
			return false, notExposed(http.StatusBadRequest, "")
		}
	}
	for _, prefer := range r.Header.Values("Prefer") {
		for _, pref := range strings.FieldsFunc(prefer, func(c rune) bool { return c == ',' || c == ';' }) {
			key, value, _ := strings.Cut(strings.ToLower(strings.TrimSpace(pref)), "=")
			switch strings.TrimSpace(key) {
			case "resolution":
				return false, notExposed(http.StatusBadRequest, "")
			case "return":
				returnsRows = returnsRows || strings.TrimSpace(value) == "representation"
			}
		}
	}
	return returnsRows, nil
}

// logicalParams carry a tree of filters in their value.
var logicalParams = map[string]bool{"and": true, "or": true, "not.and": true, "not.or": true}

// checkAppQuery checks every column the query names against the model. needSelect says the response
// would carry rows, so a call that names no columns is given the exposed ones, returned as the select
// to add.
func checkAppQuery(raw string, model proxy.AppMCPModel, needSelect bool) (string, *appRefusal) {
	query, err := url.ParseQuery(raw)
	if err != nil {
		return "", invalidQuery()
	}
	for _, key := range sortedKeys(query) {
		if key == "on_conflict" {
			return "", notExposed(http.StatusBadRequest, "")
		}
		for _, value := range query[key] {
			if ref := checkParam(model, key, value); ref != nil {
				return "", ref
			}
		}
	}
	if _, named := query["select"]; !named && needSelect {
		return strings.Join(fieldNames(model), ","), nil
	}
	return "", nil
}

// checkParam checks one query parameter. Anything that is not a parameter PostgREST reads for itself is
// a filter on the column named by its key.
func checkParam(model proxy.AppMCPModel, key, value string) *appRefusal {
	switch {
	case key == "select":
		return checkSelect(model, value)
	case key == "order":
		return checkOrder(model, value)
	case key == "columns":
		return checkNames(model, splitTop(value), func(item string) string { return item })
	case key == "limit" || key == "offset":
		return nil
	case logicalParams[key]:
		return checkTree(model, value)
	}
	return checkColumn(model, jsonBase(key))
}

// checkSelect admits plain columns, optionally aliased, cast or reached into by a JSON path. An
// embed, a function and a star all carry a parenthesis or a star and are refused whole.
func checkSelect(model proxy.AppMCPModel, value string) *appRefusal {
	return checkNames(model, splitTop(value), func(item string) string {
		if strings.ContainsAny(item, "(*") {
			return item
		}
		name, _, _ := strings.Cut(item, "::")
		if _, afterAlias, aliased := strings.Cut(name, ":"); aliased {
			name = afterAlias
		}
		return jsonBase(name)
	})
}

func checkOrder(model proxy.AppMCPModel, value string) *appRefusal {
	return checkNames(model, splitTop(value), func(item string) string {
		name, _, _ := strings.Cut(item, ".")
		return jsonBase(name)
	})
}

// checkNames reduces each item to the column it names and refuses the first that is not exposed.
func checkNames(model proxy.AppMCPModel, items []string, column func(string) string) *appRefusal {
	for _, item := range items {
		if ref := checkColumn(model, column(item)); ref != nil {
			return ref
		}
	}
	return nil
}

// checkColumn refuses name unless the model exposes it.
func checkColumn(model proxy.AppMCPModel, name string) *appRefusal {
	if _, ok := model.Field(name); !ok {
		return notExposed(http.StatusBadRequest, name)
	}
	return nil
}

// jsonBase is the column before a JSON path: `data->a->>b` reaches into `data`.
func jsonBase(name string) string {
	base, _, _ := strings.Cut(name, "->")
	return base
}

// checkTree walks `(a.eq.1,or(b.gt.2,not.and(c.is.null)))` and refuses the first column that is not exposed.
func checkTree(model proxy.AppMCPModel, value string) *appRefusal {
	inner, ok := unwrap(value)
	if !ok {
		return invalidQuery()
	}
	for _, item := range splitTop(inner) {
		if ref := checkTreeItem(model, item); ref != nil {
			return ref
		}
	}
	return nil
}

func checkTreeItem(model proxy.AppMCPModel, item string) *appRefusal {
	for name := range logicalParams {
		if rest, ok := strings.CutPrefix(item, name); ok && strings.HasPrefix(rest, "(") {
			return checkTree(model, rest)
		}
	}
	column, _, _ := strings.Cut(item, ".")
	return checkColumn(model, jsonBase(column))
}

// unwrap strips the parentheses a filter list is written in.
func unwrap(s string) (string, bool) {
	if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
		return "", false
	}
	return s[1 : len(s)-1], true
}

// splitTop splits on the commas that are neither inside parentheses nor inside double quotes.
func splitTop(s string) []string {
	var items []string
	depth, start, quoted := 0, 0, false
	for i, c := range s {
		switch {
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == ',' && depth == 0:
			items = append(items, s[start:i])
			start = i + 1
		}
	}
	return append(items, s[start:])
}

// checkAppBody reads a write body and refuses a column the caller may not write: not exposed, or
// exposed but not writable (the owner column, a generated key, a server timestamp). It returns the
// bytes to forward again.
func checkAppBody(r *http.Request, model proxy.AppMCPModel, allowMany bool) ([]byte, *appRefusal) {
	raw, ref := readAppBody(r)
	if ref != nil {
		return nil, ref
	}
	rows, ok := bodyRows(raw, allowMany)
	if !ok {
		return nil, invalidBody()
	}
	for _, row := range rows {
		for _, column := range sortedKeys(row) {
			if f, ok := model.Field(column); !ok || !f.Writable {
				return nil, notExposed(http.StatusBadRequest, column)
			}
		}
	}
	return raw, nil
}

// readAppBody reads a JSON write body under the cap, so the call can be checked and sent on again.
func readAppBody(r *http.Request) ([]byte, *appRefusal) {
	if ct := strings.ToLower(r.Header.Get("Content-Type")); ct != "" && !strings.HasPrefix(ct, "application/json") {
		return nil, invalidBody()
	}
	if r.Body == nil {
		return nil, invalidBody()
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxAppBody+1))
	if err != nil || len(raw) == 0 || len(raw) > maxAppBody {
		return nil, invalidBody()
	}
	return raw, nil
}

// bodyRows is the objects a JSON body holds: one, or for a create a non-empty list of them.
func bodyRows(raw []byte, allowMany bool) ([]map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var one map[string]json.RawMessage
	if err := dec.Decode(&one); err == nil && one != nil && !dec.More() {
		return []map[string]json.RawMessage{one}, true
	}
	if !allowMany {
		return nil, false
	}
	var many []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &many); err != nil || len(many) == 0 || slices.ContainsFunc(many, func(m map[string]json.RawMessage) bool { return m == nil }) {
		return nil, false
	}
	return many, true
}

func fieldNames(model proxy.AppMCPModel) []string {
	names := make([]string, len(model.Fields))
	for i, f := range model.Fields {
		names[i] = f.Name
	}
	return names
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
