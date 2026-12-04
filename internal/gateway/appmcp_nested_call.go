package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

// The request side of POST /app-mcp/nested/{table}: reading the body and holding it to the manifest.
// Everything here is the gateway re-checking what the MCP checked, so nothing is trusted from it, and
// none of it touches SQL (a refused call never takes a connection).

const (
	// nestedMaxRows is the most rows in one call, the parent included, and the ceiling of any relation's max.
	nestedMaxRows = 50
	opCreate      = "create"
	opUpdate      = "update"
	opDelete      = "delete"
)

// nestedLists are the rows of one relation a call writes.
type nestedLists struct {
	Create []map[string]json.RawMessage `json:"create"`
	Update []map[string]json.RawMessage `json:"update"`
	Delete []map[string]json.RawMessage `json:"delete"`
}

// nestedBody is the request body of contract section 5.1.
type nestedBody struct {
	Op       string                     `json:"op"`
	Key      map[string]json.RawMessage `json:"key"`
	Record   map[string]json.RawMessage `json:"record"`
	Children map[string]nestedLists     `json:"children"`
}

// nestedRelation is one declared relation the call writes, with the child model it resolved to.
type nestedRelation struct {
	name  string
	link  proxy.AppMCPChild
	model proxy.AppMCPModel
	lists nestedLists
}

// nestedCall is a request that passed the checks that need only the manifest.
type nestedCall struct {
	op     string
	parent proxy.AppMCPModel
	// key is the parent's key as sent, and keyText the same as the text a Row.Match takes. Both are empty on a create.
	key     map[string]json.RawMessage
	keyText map[string]string
	record  map[string]json.RawMessage
	rels    []nestedRelation
}

func (r nestedRelation) size() int {
	return len(r.lists.Create) + len(r.lists.Update) + len(r.lists.Delete)
}

// max is the relation's cap: its declared max, never above the ceiling.
func (r nestedRelation) max() int {
	if r.link.Max <= 0 || r.link.Max > nestedMaxRows {
		return nestedMaxRows
	}
	return r.link.Max
}

// keyCols are the child columns that name one child under its parent: its key without the foreign key,
// which the server supplies.
func (r nestedRelation) keyCols() []string {
	cols := make([]string, 0, len(r.model.Key))
	for _, k := range r.model.Key {
		if !slices.Contains(r.link.ForeignKey, k) {
			cols = append(cols, k)
		}
	}
	return cols
}

// nestedPath names a row of the request, as txwrite.Row.Path does.
func nestedPath(relation, kind string, i int) string {
	return fmt.Sprintf("%s.%s[%d]", relation, kind, i)
}

func tooMany(path string, limit int) *txwrite.Error {
	return &txwrite.Error{Status: http.StatusBadRequest, Code: txwrite.CodeTooMany, Path: path, Max: limit}
}

// readNested reads the body and resolves it against the manifest: the parent is exposed for the
// operation, nothing it touches keeps drafts, every relation is declared with the operations used and
// its child model exposed for them, the runtime switches allow all of it and the token may write.
func readNested(r *http.Request, app *proxy.AppMCP, restSchema, table string, scopes []string) (*nestedCall, *appRefusal) {
	body, ref := readNestedBody(r)
	if ref != nil {
		return nil, ref
	}
	parent, ok := app.ModelForTable(restSchema, table)
	if !ok || !app.Allows(parent, body.Op) {
		return nil, notExposed(http.StatusForbidden, "")
	}
	if parent.Drafts {
		return nil, notExposed(http.StatusBadRequest, "")
	}
	if !slices.Contains(scopes, scopeWrite) {
		return nil, &appRefusal{status: http.StatusForbidden, code: "insufficient_scope", scope: scopeWrite}
	}
	call := &nestedCall{op: body.Op, parent: parent, key: body.Key, record: body.Record}
	if ref := call.readKey(); ref != nil {
		return nil, ref
	}
	if call.rels, ref = resolveRelations(app, restSchema, call, body.Children); ref != nil {
		return nil, ref
	}
	if len(call.rels) == 0 {
		return nil, &appRefusal{status: http.StatusBadRequest, code: "invalid_body", message: "a nested call carries children"}
	}
	return call, nil
}

func readNestedBody(r *http.Request) (nestedBody, *appRefusal) {
	raw, ref := readAppBody(r)
	if ref != nil {
		return nestedBody{}, ref
	}
	var body nestedBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || dec.More() || (body.Op != opCreate && body.Op != opUpdate) {
		return nestedBody{}, invalidBody()
	}
	if body.Record == nil {
		body.Record = map[string]json.RawMessage{}
	}
	return body, nil
}

// readKey checks the parent's key: absent on a create, and on an update every column of the model's
// key as a scalar, nothing else.
func (c *nestedCall) readKey() *appRefusal {
	if c.op == opCreate {
		if len(c.key) > 0 {
			return &appRefusal{status: http.StatusBadRequest, code: "invalid_body", message: "a create takes no key"}
		}
		return nil
	}
	text, ok := scalarKey(c.key, c.parent.Key)
	if !ok || len(c.key) != len(c.parent.Key) {
		return &appRefusal{status: http.StatusBadRequest, code: "invalid_body", message: "an update takes the record's key"}
	}
	c.keyText = text
	return nil
}

// scalarKey is the values of cols in obj as text, or false when one is missing or not a scalar.
func scalarKey(obj map[string]json.RawMessage, cols []string) (map[string]string, bool) {
	if len(cols) == 0 {
		return nil, false
	}
	out := make(map[string]string, len(cols))
	for _, col := range cols {
		text, ok := txwrite.JSONText(obj[col])
		if !ok || text == "" {
			return nil, false
		}
		out[col] = text
	}
	return out, true
}

func resolveRelations(app *proxy.AppMCP, restSchema string, c *nestedCall, children map[string]nestedLists) ([]nestedRelation, *appRefusal) {
	var rels []nestedRelation
	for _, name := range sortedKeys(children) {
		rel, ref := resolveRelation(app, restSchema, c, name, children[name])
		if ref != nil {
			return nil, ref
		}
		if rel.size() > 0 {
			rels = append(rels, rel)
		}
	}
	return rels, nil
}

// resolveRelation holds one relation to the manifest. A refusal names the relation as its column.
func resolveRelation(app *proxy.AppMCP, restSchema string, c *nestedCall, name string, lists nestedLists) (nestedRelation, *appRefusal) {
	refuse := notExposed(http.StatusBadRequest, name)
	link, ok := c.parent.Child(name)
	if !ok {
		return nestedRelation{}, refuse
	}
	schema := link.Schema
	if schema == "" {
		schema = restSchema
	}
	model, ok := app.ModelForTable(schema, link.Table)
	rel := nestedRelation{name: name, link: link, model: model, lists: lists}
	if !ok || model.Drafts || len(rel.keyCols()) == 0 || len(link.ForeignKey) == 0 || len(link.ForeignKey) != len(link.References) {
		return nestedRelation{}, refuse
	}
	if c.op == opCreate && (len(lists.Update) > 0 || len(lists.Delete) > 0) {
		return nestedRelation{}, &appRefusal{status: http.StatusBadRequest, code: "invalid_body", message: "a create takes only children to create"}
	}
	for op, n := range map[string]int{opCreate: len(lists.Create), opUpdate: len(lists.Update), opDelete: len(lists.Delete)} {
		if n > 0 && (!slices.Contains(link.Ops, op) || !app.Allows(model, op)) {
			return nestedRelation{}, refuse
		}
	}
	if c.op == opUpdate && slices.ContainsFunc(link.References, func(col string) bool { _, ok := c.keyText[col]; return !ok }) {
		return nestedRelation{}, refuse
	}
	return rel, nil
}

// check holds the call's rows to the caps, the fields and the one-key-once rule. It runs before any
// hook, so a refused call costs nothing. The first is an appRefusal, the others a txwrite.Error.
func (c *nestedCall) check() (*appRefusal, *txwrite.Error) {
	if err := c.limits(); err != nil {
		return nil, err
	}
	if ref := c.checkFields(); ref != nil {
		return ref, nil
	}
	return nil, c.duplicates()
}

// limits enforces each relation's max and the 50 rows of the whole call, the parent included.
func (c *nestedCall) limits() *txwrite.Error {
	total := 1
	for _, r := range c.rels {
		if r.size() > r.max() {
			return tooMany(r.name, r.max())
		}
		total += r.size()
	}
	if total > nestedMaxRows {
		return tooMany("", nestedMaxRows)
	}
	return nil
}

func (c *nestedCall) checkFields() *appRefusal {
	if ref := refuseUnwritable(c.parent, c.record); ref != nil {
		return ref
	}
	for _, r := range c.rels {
		if ref := r.checkFields(); ref != nil {
			return ref
		}
	}
	return nil
}

// checkFields holds every row of the relation to the child model's own exposure, as checkAppBody does a
// write to it, and refuses a row that sends the foreign key the server fills.
func (r nestedRelation) checkFields() *appRefusal {
	for _, group := range [][]map[string]json.RawMessage{r.lists.Create, r.lists.Update, r.lists.Delete} {
		for _, e := range group {
			if e == nil {
				return invalidBody()
			}
			for _, fk := range r.link.ForeignKey {
				if _, sent := e[fk]; sent {
					return notExposed(http.StatusBadRequest, fk)
				}
			}
		}
	}
	if ref := refuseUnwritable(r.model, r.lists.Create...); ref != nil {
		return ref
	}
	return r.checkNamed()
}

// checkNamed checks the rows that name an existing child: its whole key is there, an update changes
// something, a delete carries nothing else.
func (r nestedRelation) checkNamed() *appRefusal {
	for _, e := range r.lists.Update {
		fields := r.fieldsOf(e)
		if _, ok := scalarKey(e, r.keyCols()); !ok || len(fields) == 0 {
			return invalidBody()
		}
		if ref := refuseUnwritable(r.model, fields); ref != nil {
			return ref
		}
	}
	for _, e := range r.lists.Delete {
		if _, ok := scalarKey(e, r.keyCols()); !ok || len(r.fieldsOf(e)) > 0 {
			return invalidBody()
		}
	}
	return nil
}

// fieldsOf is a row without the columns that name the child.
func (r nestedRelation) fieldsOf(e map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(e))
	for name, v := range e {
		if !slices.Contains(r.keyCols(), name) {
			out[name] = v
		}
	}
	return out
}

// duplicates refuses a child key that appears more than once across the update and delete lists.
func (c *nestedCall) duplicates() *txwrite.Error {
	for _, r := range c.rels {
		seen := map[string]bool{}
		for _, group := range []struct {
			kind string
			rows []map[string]json.RawMessage
		}{{opUpdate, r.lists.Update}, {opDelete, r.lists.Delete}} {
			for i, e := range group.rows {
				text, _ := scalarKey(e, r.keyCols())
				k, _ := json.Marshal(text)
				if seen[string(k)] {
					return &txwrite.Error{Status: http.StatusBadRequest, Code: txwrite.CodeDuplicateKey, Path: nestedPath(r.name, group.kind, i)}
				}
				seen[string(k)] = true
			}
		}
	}
	return nil
}
