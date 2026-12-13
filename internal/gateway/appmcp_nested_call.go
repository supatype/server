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

// The request side of POST /app-mcp/nested/{table} and POST /nested/v1/{table}: reading the body and
// holding it to the manifest. On the MCP route everything here is the gateway re-checking what the MCP
// checked, so nothing is trusted from it. What the two routes read differently is behind nestedRules, and
// none of it touches SQL (a refused call never takes a connection).

const (
	opCreate = "create"
	opUpdate = "update"
	opDelete = "delete"
)

// nestedLists are the rows of one relation a call writes.
type nestedLists struct {
	Create []map[string]json.RawMessage `json:"create"`
	Update []map[string]json.RawMessage `json:"update"`
	Delete []map[string]json.RawMessage `json:"delete"`
}

// nestedGroup is one of a relation's lists, with the op it stands for.
type nestedGroup struct {
	kind string
	rows []map[string]json.RawMessage
}

// groups are the lists in the order create, update, delete.
func (l nestedLists) groups() []nestedGroup {
	return []nestedGroup{{opCreate, l.Create}, {opUpdate, l.Update}, {opDelete, l.Delete}}
}

// nestedBody is the request body of contract section 5.1.
type nestedBody struct {
	Op       string                     `json:"op"`
	Key      map[string]json.RawMessage `json:"key"`
	Record   map[string]json.RawMessage `json:"record"`
	Children map[string]nestedLists     `json:"children"`

	VersionBump     string `json:"version_bump"`
	ChangeSummary   string `json:"change_summary"`
	ExpectedVersion string `json:"expected_version"`
}

func (b nestedBody) versions() versionSettings {
	return versionSettings{bump: b.VersionBump, summary: b.ChangeSummary, expected: b.ExpectedVersion}
}

// nestedRelation is one declared relation the call writes, with the child model it resolved to.
type nestedRelation struct {
	name  string
	link  proxy.AppMCPChild
	model proxy.AppMCPModel
	lists nestedLists
	// keyCols are the child columns that name one child under its parent, read once for the relation.
	keyCols []string
}

// nestedCall is a request that passed the checks that need only the manifest.
type nestedCall struct {
	rules  nestedRules
	op     string
	parent proxy.AppMCPModel
	// key is the parent's key as sent, and keyText the same as the text a Row.Match takes. Both are empty on a create.
	key     map[string]json.RawMessage
	keyText map[string]string
	record  map[string]json.RawMessage
	rels    []nestedRelation
	// versions are the version settings the body carried, checked.
	versions versionSettings
}

func (r nestedRelation) size() int {
	return len(r.lists.Create) + len(r.lists.Update) + len(r.lists.Delete)
}

// nestedPath names a row of the request, as txwrite.Row.Path does.
func nestedPath(relation, kind string, i int) string {
	return fmt.Sprintf("%s.%s[%d]", relation, kind, i)
}

func tooMany(path string, limit int) *txwrite.Error {
	return &txwrite.Error{Status: http.StatusBadRequest, Code: txwrite.CodeTooMany, Path: path, Max: limit}
}

// readNested is readNestedWith for the app MCP: the parent is exposed for the operation, every relation
// is declared with the operations used and its child model exposed for them, the runtime switches allow
// all of it and the token may write.
func readNested(r *http.Request, app *proxy.AppMCP, restSchema, table string, scopes []string) (*nestedCall, *appRefusal) {
	return readNestedWith(r, mcpRules{app: app, scopes: scopes}, restSchema, table)
}

// readNestedWith reads the body and resolves it against the manifest as rules read it: the parent
// is allowed the operation, nothing it touches keeps drafts and every relation is declared with the
// operations used.
func readNestedWith(r *http.Request, rules nestedRules, restSchema, table string) (*nestedCall, *appRefusal) {
	body, ref := readNestedBody(r)
	if ref != nil {
		return nil, ref
	}
	parent, ok := rules.model(restSchema, table)
	if !ok || !rules.allows(parent, body.Op) {
		return nil, notExposed(http.StatusForbidden, "")
	}
	if parent.Drafts {
		return nil, notExposed(http.StatusBadRequest, "")
	}
	if ref := rules.mayWrite(); ref != nil {
		return nil, ref
	}
	if ref := checkVersionSettings(body.versions(), rules, parent.Versions); ref != nil {
		return nil, ref
	}
	call := &nestedCall{rules: rules, op: body.Op, parent: parent, key: body.Key, record: body.Record, versions: body.versions()}
	if ref := call.readKey(); ref != nil {
		return nil, ref
	}
	if call.rels, ref = resolveRelations(restSchema, call, body.Children); ref != nil {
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
	if !exactNestedKeys(raw) {
		return nestedBody{}, invalidBody()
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

func resolveRelations(restSchema string, c *nestedCall, children map[string]nestedLists) ([]nestedRelation, *appRefusal) {
	var rels []nestedRelation
	for _, name := range sortedKeys(children) {
		rel, ref := resolveRelation(restSchema, c, name, children[name])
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
func resolveRelation(restSchema string, c *nestedCall, name string, lists nestedLists) (nestedRelation, *appRefusal) {
	refuse := notExposed(http.StatusBadRequest, name)
	link, ok := c.parent.Child(name)
	if !ok {
		return nestedRelation{}, refuse
	}
	schema := link.Schema
	if schema == "" {
		schema = restSchema
	}
	model, ok := c.rules.model(schema, link.Table)
	rel := nestedRelation{name: name, link: link, model: model, lists: lists, keyCols: childKeyColumns(link, model)}
	if !ok || model.Drafts || (len(rel.keyCols) == 0 && !link.IsHasOne()) || len(link.ForeignKey) == 0 || len(link.ForeignKey) != len(link.References) {
		return nestedRelation{}, refuse
	}
	if link.IsHasOne() && (!c.rules.hasOne() || len(lists.Delete) > 0) {
		return nestedRelation{}, refuse
	}
	if c.op == opCreate && (len(lists.Update) > 0 || len(lists.Delete) > 0) {
		return nestedRelation{}, &appRefusal{status: http.StatusBadRequest, code: "invalid_body", message: "a create takes only children to create"}
	}
	for _, g := range lists.groups() {
		if len(g.rows) > 0 && (!slices.Contains(link.Ops, g.kind) || !c.rules.allows(model, g.kind)) {
			return nestedRelation{}, refuse
		}
	}
	if c.op == opUpdate && slices.ContainsFunc(link.References, func(col string) bool { _, ok := c.keyText[col]; return !ok }) {
		return nestedRelation{}, refuse
	}
	return rel, nil
}

// childKeyColumns are the child columns that name one child under its parent. A has-one is named by the
// parent alone, so it has none: its row is found by the foreign key, whatever key the child table has.
func childKeyColumns(link proxy.AppMCPChild, model proxy.AppMCPModel) []string {
	if link.IsHasOne() {
		return nil
	}
	return link.KeyColumns(model.Key)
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
		if r.size() > r.link.EffectiveMax() {
			return tooMany(r.name, r.link.EffectiveMax())
		}
		total += r.size()
	}
	if total > proxy.AppMCPChildCeiling {
		return tooMany("", proxy.AppMCPChildCeiling)
	}
	return nil
}

func (c *nestedCall) checkFields() *appRefusal {
	if ref := c.rules.unwritable(c.parent, c.record); ref != nil {
		return ref
	}
	for _, r := range c.rels {
		if ref := r.checkFields(c.rules); ref != nil {
			return ref
		}
	}
	return nil
}

// checkFields holds every row of the relation to what the rules let the child model's fields take, as
// checkAppBody does a write to it, and refuses a row that sends the foreign key the server fills.
func (r nestedRelation) checkFields(rules nestedRules) *appRefusal {
	for _, group := range r.lists.groups() {
		for _, e := range group.rows {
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
	if ref := rules.unwritable(r.model, r.lists.Create...); ref != nil {
		return ref
	}
	return r.checkNamed(rules)
}

// checkNamed checks the rows that name an existing child: its whole key is there, an update changes
// something, a delete carries nothing else.
func (r nestedRelation) checkNamed(rules nestedRules) *appRefusal {
	for _, e := range r.lists.Update {
		fields := r.fieldsOf(e)
		if _, ok := scalarKey(e, r.keyCols); (!ok && !r.link.IsHasOne()) || len(fields) == 0 {
			return invalidBody()
		}
		if ref := rules.unwritable(r.model, fields); ref != nil {
			return ref
		}
	}
	for _, e := range r.lists.Delete {
		if _, ok := scalarKey(e, r.keyCols); !ok || len(r.fieldsOf(e)) > 0 {
			return invalidBody()
		}
	}
	return nil
}

// fieldsOf is a row without the columns that name the child.
func (r nestedRelation) fieldsOf(e map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(e))
	for name, v := range e {
		if !slices.Contains(r.keyCols, name) {
			out[name] = v
		}
	}
	return out
}

// duplicates refuses a child key that appears more than once across the update and delete lists.
func (c *nestedCall) duplicates() *txwrite.Error {
	for _, r := range c.rels {
		seen := map[string]bool{}
		for _, group := range r.lists.groups() {
			if group.kind == opCreate {
				continue
			}
			for i, e := range group.rows {
				text, _ := scalarKey(e, r.keyCols)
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
