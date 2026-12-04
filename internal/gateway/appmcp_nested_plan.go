package gateway

import (
	"encoding/json"
	"maps"

	"github.com/supatype/server/internal/txwrite"
)

// The plan side of POST /app-mcp/nested/{table} (spec section 5): a checked call becomes one
// txwrite.Plan. Tables and columns come from the manifest and the catalog, never from the request.

// nestedTables are the call's tables, with their columns read from the catalog.
type nestedTables struct {
	parent   txwrite.Table
	children map[string]txwrite.Table // by relation
}

// stepRole says what a step of the plan wrote, to put its rows in the answer.
type stepRole struct {
	relation string
	kind     string // parentKind, or "created", "updated" or "deleted"
}

const parentKind = "parent"

// nestedPlan is a plan and what each of its steps is for.
type nestedPlan struct {
	plan  txwrite.Plan
	roles []stepRole
}

func (p *nestedPlan) add(table txwrite.Table, op txwrite.Op, rows []txwrite.Row, role stepRole) {
	if len(rows) == 0 {
		return
	}
	p.plan.Steps = append(p.plan.Steps, txwrite.Step{Table: table, Op: op, Rows: rows})
	p.roles = append(p.roles, role)
}

// build is the plan for the call. A create inserts the parent, then its children taking their foreign
// key from it. An update locks the parent as the caller, updates it when fields came, then deletes,
// updates and inserts children, so a unique value can move from a deleted child to a new one.
func (c *nestedCall) build(t nestedTables) nestedPlan {
	var p nestedPlan
	if c.op == opCreate {
		p.add(t.parent, txwrite.OpInsert, []txwrite.Row{{Fields: c.record}}, stepRole{kind: parentKind})
		for _, r := range c.rels {
			p.add(t.children[r.name], txwrite.OpInsert, r.insertRows(nil, nil), stepRole{r.name, "created"})
		}
		return p
	}
	p.plan.Guard = txwrite.LockGuard(t.parent, c.keyText)
	if len(c.record) > 0 {
		p.add(t.parent, txwrite.OpUpdate, []txwrite.Row{{Match: c.keyText, Fields: c.record}}, stepRole{kind: parentKind})
	}
	for _, r := range c.rels {
		p.add(t.children[r.name], txwrite.OpDelete, r.deleteRows(c.keyText), stepRole{r.name, "deleted"})
	}
	for _, r := range c.rels {
		p.add(t.children[r.name], txwrite.OpUpdate, r.updateRows(c.keyText), stepRole{r.name, "updated"})
	}
	for _, r := range c.rels {
		p.add(t.children[r.name], txwrite.OpInsert, r.insertRows(c.key, c.keyText), stepRole{r.name, "created"})
	}
	return p
}

// insertRows are the children to create. With no parent key (the parent is being created in step 0) the
// foreign key is taken from the parent's written row, which runs the child's hooks inside the
// transaction. With it, the key is written into the row and the hooks run before the transaction.
func (r nestedRelation) insertRows(parentKey map[string]json.RawMessage, parent map[string]string) []txwrite.Row {
	rows := make([]txwrite.Row, len(r.lists.Create))
	for i, e := range r.lists.Create {
		row := txwrite.Row{Index: i, Path: nestedPath(r.name, opCreate, i), Fields: maps.Clone(e)}
		for j, fk := range r.link.ForeignKey {
			if parentKey == nil {
				if row.From == nil {
					row.From = map[string]txwrite.Ref{}
				}
				row.From[fk] = txwrite.Ref{Step: 0, Row: 0, Column: r.link.References[j]}
			} else {
				row.Fields[fk] = parentKey[r.link.References[j]]
			}
		}
		if parentKey != nil {
			row.Pinned = r.pinned(parent)
		}
		rows[i] = row
	}
	return rows
}

// pinned is the foreign key of a child written under an existing parent, as text, so a before hook cannot
// move the child to another parent.
func (r nestedRelation) pinned(parent map[string]string) map[string]string {
	pin := make(map[string]string, len(r.link.ForeignKey))
	for j, fk := range r.link.ForeignKey {
		pin[fk] = parent[r.link.References[j]]
	}
	return pin
}

// match is the statement's WHERE for a child: its own key and its foreign key, so a child of another
// parent is never touched, even one the caller may write.
func (r nestedRelation) match(e map[string]json.RawMessage, parent map[string]string) map[string]string {
	match, _ := scalarKey(e, r.keyCols())
	for j, fk := range r.link.ForeignKey {
		match[fk] = parent[r.link.References[j]]
	}
	return match
}

func (r nestedRelation) updateRows(parent map[string]string) []txwrite.Row {
	rows := make([]txwrite.Row, len(r.lists.Update))
	for i, e := range r.lists.Update {
		rows[i] = txwrite.Row{Index: i, Path: nestedPath(r.name, opUpdate, i), Fields: r.fieldsOf(e), Match: r.match(e, parent), Pinned: r.pinned(parent)}
	}
	return rows
}

func (r nestedRelation) deleteRows(parent map[string]string) []txwrite.Row {
	rows := make([]txwrite.Row, len(r.lists.Delete))
	for i, e := range r.lists.Delete {
		rows[i] = txwrite.Row{Index: i, Path: nestedPath(r.name, opDelete, i), Match: r.match(e, parent)}
	}
	return rows
}

// nestedAnswer is the 200 body of contract section 5.1. Record is absent when no parent field changed.
type nestedAnswer struct {
	Record   json.RawMessage         `json:"record,omitempty"`
	Children map[string]nestedResult `json:"children"`
}

// nestedResult is what one relation's rows came to.
type nestedResult struct {
	Created []json.RawMessage `json:"created"`
	Updated []json.RawMessage `json:"updated"`
	Deleted []json.RawMessage `json:"deleted"`
}

// answer is the body for a call that ran. A deleted child is answered by the key the caller named: the
// statement matched it under this parent or the call would have failed.
func (c *nestedCall) answer(roles []stepRole, written []txwrite.Written) nestedAnswer {
	out := nestedAnswer{Children: make(map[string]nestedResult, len(c.rels))}
	for _, r := range c.rels {
		out.Children[r.name] = nestedResult{Created: []json.RawMessage{}, Updated: []json.RawMessage{}, Deleted: r.deletedKeys()}
	}
	for _, w := range written {
		role := roles[w.Step]
		if role.kind == parentKind {
			out.Record = json.RawMessage(w.Record)
			continue
		}
		res := out.Children[role.relation]
		switch role.kind {
		case "created":
			res.Created = append(res.Created, json.RawMessage(w.Record))
		case "updated":
			res.Updated = append(res.Updated, json.RawMessage(w.Record))
		}
		out.Children[role.relation] = res
	}
	return out
}

func (r nestedRelation) deletedKeys() []json.RawMessage {
	out := make([]json.RawMessage, len(r.lists.Delete))
	for i, e := range r.lists.Delete {
		out[i], _ = json.Marshal(e) // a map of raw JSON already decoded from a request: it encodes
	}
	return out
}
