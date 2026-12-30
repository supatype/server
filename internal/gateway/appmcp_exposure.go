package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/supatype/server/internal/pgrstlogic"
	"github.com/supatype/server/internal/proxy"
)

// Exposure enforcement for the app MCP's data calls (Phase-15.6-App-MCP-Contract section 4, steps 1 to
// 3). The gateway reads what the developer declared in the route manifest and refuses everything
// else, so a bug in the MCP's own tool code cannot reach past it. The default is refusal: a table, a
// column or a query parameter is admitted only by being named in the manifest.

const (
	scopeRead  = "mcp:read"
	scopeWrite = "mcp:write"

	// maxAppBody bounds a write body the gateway reads to check its columns: the arguments of a tool
	// call, with room for what a bulk or nested body wraps them in.
	maxAppBody = proxy.AppMCPMaxArgsBytes + 64<<10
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

// requireWrite is the refusal a token without the write scope gets, nil when it has it.
func requireWrite(scopes []string) *appRefusal {
	if slices.Contains(scopes, scopeWrite) {
		return nil
	}
	return &appRefusal{status: http.StatusForbidden, code: "insufficient_scope", scope: scopeWrite}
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
	if fn, ok := appRPCFor(r); ok {
		return checkAppRPC(r, fn, app, schema, scopes)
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
	if op != "read" {
		if ref := requireWrite(scopes); ref != nil {
			return nil, ref
		}
	}
	returns, ref := checkAppHeaders(r, schema)
	if ref != nil {
		return nil, ref
	}
	addSelect, ref := checkAppQuery(r.URL.RawQuery, model, op == "read" || returns)
	if ref != nil {
		return nil, ref
	}
	if op == "update" || op == "delete" {
		if ref := requireKeyFilters(r.URL.RawQuery, model); ref != nil {
			return nil, ref
		}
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
	case key == "select" || key == "columns":
		return checkNames(model, strings.Split(value, ","), func(item string) (string, bool) { return item, plainIdentifier(item) })
	case key == "order":
		return checkNames(model, strings.Split(value, ","), orderColumn)
	case key == "limit" || key == "offset":
		return nil
	case key == "and" || key == "or":
		return checkLogic(model, value)
	case strings.HasPrefix(key, "not."):
		return &appRefusal{status: http.StatusBadRequest, code: "invalid_query", message: "not filters are not available on the app MCP"}
	}
	return checkNames(model, []string{key}, filterKeyColumn)
}

// jsonPathTail is what may follow a filter's column: a JSON path of plain keys, no quotes.
var jsonPathTail = regexp.MustCompile(`^(->>?[A-Za-z0-9_]+)*$`)

// filterKeyColumn is the column a filter key names: a plain identifier, optionally followed by a JSON
// path of plain keys.
func filterKeyColumn(key string) (string, bool) {
	base, tail, found := strings.Cut(key, "->")
	if found {
		tail = "->" + tail
	}
	return base, plainIdentifier(base) && jsonPathTail.MatchString(tail)
}

// checkNames reduces each item to the column it names and refuses the first that is not a plain
// column the model exposes. An item that is anything else (a quote, a backslash, a JSON path, a
// cast, an alias, an embed, a function, a star) is refused whole: those are the places a parser that
// splits the value differently from PostgREST could be made to read a column this check never saw.
func checkNames(model proxy.AppMCPModel, items []string, column func(string) (string, bool)) *appRefusal {
	for _, item := range items {
		name, ok := column(item)
		if !ok {
			return notExposed(http.StatusBadRequest, item)
		}
		if ref := checkColumn(model, name); ref != nil {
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
	if ref := refuseUnwritable(model, rows...); ref != nil {
		return nil, ref
	}
	return raw, nil
}

// refuseUnwritable is the first column of rows that is not an exposed, writable field of model, as a
// not_exposed refusal. Every write a call carries is held to it: a create or update body, a bulk record
// and the rows of a nested write.
func refuseUnwritable(model proxy.AppMCPModel, rows ...map[string]json.RawMessage) *appRefusal {
	for _, row := range rows {
		for _, column := range sortedKeys(row) {
			if f, ok := model.Field(column); !ok || !f.Writable {
				return notExposed(http.StatusBadRequest, column)
			}
		}
	}
	return nil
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
	if len(raw) > maxAppBody {
		ref := invalidBody()
		ref.message = fmt.Sprintf("the request body is over %d bytes", maxAppBody)
		return nil, ref
	}
	if err != nil || len(raw) == 0 {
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

// plainIdentifier reports whether s is a bare SQL identifier: letters, digits and underscores, not
// starting with a digit.
func plainIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		letter := c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !letter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// orderModifiers are what may follow a column in an order item.
var orderModifiers = []string{"asc", "desc", "nullsfirst", "nullslast"}

// orderColumn is the column of an order item: a plain identifier, optionally followed by the
// direction and nulls modifiers, and nothing else.
func orderColumn(item string) (string, bool) {
	parts := strings.Split(item, ".")
	for _, modifier := range parts[1:] {
		if !slices.Contains(orderModifiers, modifier) {
			return "", false
		}
	}
	return parts[0], plainIdentifier(parts[0])
}

// requireKeyFilters refuses a PATCH or DELETE that does not pin one record: every key column of the
// model must carry an `eq` filter with a value. Another filter, or none, would change or remove every
// row the caller can see that matches it.
func requireKeyFilters(raw string, model proxy.AppMCPModel) *appRefusal {
	refusal := &appRefusal{
		status: http.StatusBadRequest, code: "invalid_query",
		message: "an update or delete must name the record by an eq filter on every key column",
	}
	query, err := url.ParseQuery(raw)
	if err != nil || len(model.Key) == 0 {
		return refusal
	}
	for _, column := range model.Key {
		values := query[column]
		if len(values) != 1 || len(values[0]) <= len("eq.") || !strings.HasPrefix(values[0], "eq.") {
			return refusal
		}
	}
	return nil
}

// checkLogic admits an `or=` or `and=` parameter only as the keyset cursor's logic tree: every column
// an exposed field, every operator on the filter allow-list, every value a plain literal, at most
// two groups deep (pgrstlogic.Check). Anything else is the same not_exposed refusal an unexposed
// column gets, naming the part that was refused.
func checkLogic(model proxy.AppMCPModel, value string) *appRefusal {
	offender, ok := pgrstlogic.Check(value, func(column string) bool {
		_, exposed := model.Field(column)
		return exposed
	})
	if ok {
		return nil
	}
	return notExposed(http.StatusBadRequest, offender)
}
