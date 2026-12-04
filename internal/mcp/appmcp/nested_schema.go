package appmcp

import (
	"fmt"
	"strings"
)

func joinNames(names []string) string { return strings.Join(names, ", ") }

// addNestedProps adds the children arguments of op to a create or update input schema, and confirm to an
// update that can delete children of a model that asks first.
func addNestedProps(m Model, props schema, op string) {
	for _, r := range m.nestedFor(op) {
		props[r.Field] = r.argumentSchema(op)
	}
	if op == OpUpdate && m.nestedConfirms() {
		props[confirmField] = confirmProperty
	}
}

func (r nestedRel) argumentSchema(op string) schema {
	if op == OpCreate {
		return r.list(r.createItem(), fmt.Sprintf("%s to create together with this record, at most %d. All or nothing with the record. %s",
			r.records(), r.Max, r.parentLink()))
	}
	props := schema{}
	if r.has(OpCreate) {
		props[OpCreate] = r.list(r.createItem(), "records to create under this one")
	}
	if r.has(OpUpdate) {
		props[OpUpdate] = r.list(r.updateItem(), "records to change: each with its key and the fields to change")
	}
	if r.has(OpDelete) {
		props[OpDelete] = r.list(r.deleteItem(), "records to delete: each with its key only")
	}
	s := objectSchema(props, nil)
	s["description"] = fmt.Sprintf("Changes to the %s of this record, in one transaction with the rest of this call and at most %d in all. "+
		"A record you do not list is left as it is: nothing is deleted by leaving it out. A key must belong to this record. %s",
		r.records(), r.Max, r.parentLink())
	return s
}

func (r nestedRel) list(item schema, description string) schema {
	return schema{"type": "array", "items": item, "maxItems": r.Max, "description": description}
}

func (r nestedRel) createItem() schema {
	props, required := writeProps(r.createFields())
	return objectSchema(props, required)
}

// updateItem is the child's key, required, and the fields it may change.
func (r nestedRel) updateItem() schema {
	props, required := keyColumnProps(r.model, r.keyCols())
	fields, _ := writeProps(r.updateFields())
	for name, s := range fields {
		props[name] = s
	}
	return objectSchema(props, required)
}

func (r nestedRel) deleteItem() schema {
	props, required := keyColumnProps(r.model, r.keyCols())
	return objectSchema(props, required)
}
