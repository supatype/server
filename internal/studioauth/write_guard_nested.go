package studioauth

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/supatype/server/internal/proxy"
)

// A nested write (POST /nested/v1/{table}) puts a parent row and its child rows in one call, so the
// protected-column rules of write_guard.go apply to every table the call touches: the parent and each
// child table its `children` names. A table the manifest cannot resolve, or a body the guard cannot
// read, is refused, since forwarding what could not be checked would forward whatever it said.

const nestedPrefix = "/nested/v1/"

// nestedTable is the parent table a nested path names, when it names exactly one.
func nestedTable(path string) (string, bool) {
	table, ok := strings.CutPrefix(strings.TrimRight(path, "/"), nestedPrefix)
	if !ok || table == "" || strings.Contains(table, "/") {
		return "", false
	}
	return table, true
}

// checksOwnTables reports whether the write names its tables in the body, so the table in the path
// (empty or not the only one) cannot decide that nothing is protected.
func (k writeKind) checksOwnTables() bool {
	return k == writeRPCCreate || k == writeRPCDraft || k == writeRPCIncrement || k == writeNested
}

// nestedBodyKeys are the only names a nested body may use, spelled exactly. The route reads the same
// names and refuses any other, so a key that differs only in case cannot be read by the route and missed here.
var nestedBodyKeys = []string{"op", "key", "record", "children", "version_bump", "change_summary", "expected_version"}

// nestedListNames are the lists a relation may carry.
var nestedListNames = []string{"create", "update", "delete"}

// nestedLists are one relation's lists of rows, by list name (create, update, delete).
type nestedLists map[string][]map[string]json.RawMessage

// nested guards the parent and every child of a nested write, and returns the body to forward.
func (g writeGuard) nested(body []byte, parent string) ([]byte, bool) {
	var call map[string]json.RawMessage
	if err := json.Unmarshal(body, &call); err != nil || call == nil {
		return nil, g.refuse(http.StatusBadRequest, "the request body must be a JSON object")
	}
	for name := range call {
		if !slices.Contains(nestedBodyKeys, name) {
			return nil, g.refuse(http.StatusBadRequest, "\""+name+"\" is not a field of a nested write")
		}
	}
	var models map[string]proxy.ModelMeta
	if g.c.Manifest != nil {
		if m := g.c.Manifest(g.req); m != nil {
			models = m.Models
		}
	}
	meta, ok := modelForTable(models, parent)
	if !ok {
		return nil, g.refuse(http.StatusForbidden, "Studio cannot write \""+parent+"\" through a nested call")
	}
	if !g.nestedParent(call, parent) || !g.nestedChildren(call, meta, models) {
		return nil, false
	}
	return mustMarshal(call), true
}

// modelForTable is the models map entry whose table is table.
func modelForTable(models map[string]proxy.ModelMeta, table string) (proxy.ModelMeta, bool) {
	for name, meta := range models {
		if meta.TableName(name) == table {
			return meta, true
		}
	}
	return proxy.ModelMeta{}, false
}

// nestedParent guards the call's own record: a create takes the caller as owner and drops what the
// database fills, an update may not change a protected column of the row `key` names.
func (g writeGuard) nestedParent(call map[string]json.RawMessage, table string) bool {
	prot := g.tables[table]
	if tableUnprotected(prot) {
		return true
	}
	var record map[string]json.RawMessage
	if len(call["record"]) > 0 && (json.Unmarshal(call["record"], &record) != nil || record == nil) {
		return g.refuse(http.StatusBadRequest, "the record of a nested write must be a JSON object")
	}
	if record == nil {
		record = map[string]json.RawMessage{}
	}
	var op string
	_ = json.Unmarshal(call["op"], &op)
	switch op {
	case "create":
		fillCreate(record, prot, g.sub)
		call["record"] = mustMarshal(record)
		return true
	case "update":
		var key map[string]json.RawMessage
		if json.Unmarshal(call["key"], &key) != nil || key == nil {
			return g.refuse(http.StatusBadRequest, "an update needs the key of the record")
		}
		return g.unchanged(mustMarshal(record), table, prot, matchKey(key, nil), g.req.Header.Get("Content-Profile"))
	}
	return g.refuse(http.StatusBadRequest, "a nested write is a create or an update")
}

// matchKey is the filter that selects the row a key names, on `columns` or, when none are given, on
// every column the key carries.
func matchKey(key map[string]json.RawMessage, columns []string) url.Values {
	filter := url.Values{}
	for name, value := range key {
		if columns == nil || slices.Contains(columns, name) {
			filter.Set(name, "eq."+rawText(value))
		}
	}
	return filter
}

// nestedChildren guards each relation the call names, through the child table the manifest gives it.
func (g writeGuard) nestedChildren(call map[string]json.RawMessage, parent proxy.ModelMeta, models map[string]proxy.ModelMeta) bool {
	if len(call["children"]) == 0 {
		return true
	}
	var children map[string]nestedLists
	if err := json.Unmarshal(call["children"], &children); err != nil {
		return g.refuse(http.StatusBadRequest, "the children of a nested write must be lists of rows by relation")
	}
	var key map[string]json.RawMessage
	_ = json.Unmarshal(call["key"], &key) // absent on a create, and the route refuses a key it cannot read
	for name, lists := range children {
		for list := range lists {
			if !slices.Contains(nestedListNames, list) {
				return g.refuse(http.StatusBadRequest, "\""+list+"\" is not a list of a nested write")
			}
		}
		if !g.nestedRelation(name, lists, parent, models, key) {
			return false
		}
	}
	call["children"] = mustMarshal(children)
	return true
}

func (g writeGuard) nestedRelation(name string, lists nestedLists, parent proxy.ModelMeta, models map[string]proxy.ModelMeta, key map[string]json.RawMessage) bool {
	i := slices.IndexFunc(parent.Children, func(c proxy.AppMCPChild) bool { return c.Field == name })
	if i < 0 {
		return g.refuse(http.StatusBadRequest, "\""+name+"\" is not a relation Studio may write through a nested call")
	}
	link := parent.Children[i]
	child, ok := modelForTable(models, link.Table)
	if !ok {
		return g.refuse(http.StatusForbidden, "Studio cannot write \""+link.Table+"\" through a nested call")
	}
	prot := g.tables[link.Table]
	if tableUnprotected(prot) {
		return true
	}
	for _, row := range lists["create"] {
		fillCreate(row, prot, g.sub)
	}
	for _, row := range lists["update"] {
		if !g.childUnchanged(row, link, child, key) {
			return false
		}
	}
	return true
}

// childUnchanged checks one child row an update names: by its key columns, or for a has-one by the
// parent's key, since a detail row is the one the parent points at.
func (g writeGuard) childUnchanged(row map[string]json.RawMessage, link proxy.AppMCPChild, child proxy.ModelMeta, key map[string]json.RawMessage) bool {
	filter, ok := g.childFilter(row, link, child, key)
	if !ok {
		return false
	}
	return g.unchanged(mustMarshal(row), link.Table, g.tables[link.Table], filter, g.req.Header.Get("Content-Profile"))
}

// childFilter selects the stored child row an update names.
func (g writeGuard) childFilter(row map[string]json.RawMessage, link proxy.AppMCPChild, child proxy.ModelMeta, key map[string]json.RawMessage) (url.Values, bool) {
	if link.IsHasOne() {
		return g.detailFilter(link, key)
	}
	keyColumns := link.KeyColumns(child.KeyColumns())
	for _, column := range keyColumns {
		if _, ok := row[column]; !ok {
			return nil, g.refuse(http.StatusBadRequest, "a child update needs the key of the row: "+column)
		}
	}
	return matchKey(row, keyColumns), true
}

// detailFilter selects the row of a has-one relation: the one whose foreign key holds the parent's key.
func (g writeGuard) detailFilter(link proxy.AppMCPChild, key map[string]json.RawMessage) (url.Values, bool) {
	filter := url.Values{}
	for i, column := range link.ForeignKey {
		if i >= len(link.References) || len(key[link.References[i]]) == 0 {
			return nil, g.refuse(http.StatusBadRequest, "a detail update needs the key of the record")
		}
		filter.Set(column, "eq."+rawText(key[link.References[i]]))
	}
	return filter, true
}
