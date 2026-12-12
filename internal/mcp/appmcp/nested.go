package appmcp

import (
	"fmt"
	"slices"

	"github.com/supatype/server/internal/proxy"
)

// nestedOpOrder is the order the ops are spelled in, in schemas and in what is sent.
var nestedOpOrder = []string{OpCreate, OpUpdate, OpDelete}

// nestedRel is a declared child relation whose child model the manifest also exposes: the relations
// a create or update tool can be given children for.
type nestedRel struct {
	Child
	model Model
	// ops are the declared ops the child model exposes too, in nestedOpOrder.
	ops []string
	// keyCols are the columns that name one of the child's records inside its parent: the model's key
	// without the foreign key, which the server fills from the parent. A child whose key is only the
	// foreign key cannot be addressed one by one, and the gateway refuses such a relation.
	keyCols []string
}

// link is the relation as the gateway's manifest types know it, for the rules both sides share.
func (c Child) link() proxy.AppMCPChild {
	return proxy.AppMCPChild{ForeignKey: c.ForeignKey, Max: c.Max, Kind: c.Kind}
}

func (r nestedRel) has(op string) bool { return slices.Contains(r.ops, op) }

// offeredOn is true when the tool for op takes this relation: a create takes only creates, an update
// takes whichever ops the relation lists.
func (r nestedRel) offeredOn(op string) bool {
	if op == OpCreate {
		return r.has(OpCreate)
	}
	return len(r.ops) > 0
}

// writable are the child's fields minus the foreign key, which the server fills from the parent.
func (r nestedRel) writable(fields []Field) []Field {
	var out []Field
	for _, f := range fields {
		if !slices.Contains(r.ForeignKey, f.Name) {
			out = append(out, f)
		}
	}
	return out
}

func (r nestedRel) createFields() []Field { return r.writable(r.model.CreateFields()) }
func (r nestedRel) updateFields() []Field { return r.writable(r.model.UpdateFields()) }

// records is how the relation names its records in a description.
func (r nestedRel) records() string { return r.model.Model + " records" }

// count names n of the relation's records, as a person would read it: "1 Field record", "3 Field records".
func (r nestedRel) count(n int) string {
	if n == 1 {
		return "1 " + r.model.Model + " record"
	}
	return fmt.Sprintf("%d %s", n, r.records())
}

func schemaName(s string) string {
	if s == "" {
		return "public"
	}
	return s
}

// resolveNested sets each model's nested relations. It runs once when the manifest is read from the
// gateway, before it is cached, so a request builds its server from them as they are.
func (mf Manifest) resolveNested() {
	for i := range mf.Models {
		mf.Models[i].nested = resolveNestedFor(mf.Models[i], mf.Models)
	}
}

// resolveNestedFor finds the child model of each relation the model declares. A relation whose child is not
// in the manifest, keeps drafts, shares a name with a field of the parent, or has no op left to offer is
// left out, as is every relation of a model that keeps drafts (the gateway refuses those).
func resolveNestedFor(m Model, all []Model) []nestedRel {
	if m.Drafts {
		return nil
	}
	var out []nestedRel
	for _, ch := range m.Children {
		if rel, ok := resolveChild(m, ch, all); ok {
			out = append(out, rel)
		}
	}
	return out
}

func resolveChild(parent Model, ch Child, all []Model) (nestedRel, bool) {
	if _, clash := parent.Field(ch.Field); clash || ch.Field == "" || ch.Field == confirmField || ch.link().IsHasOne() {
		return nestedRel{}, false
	}
	ch.Max = ch.link().EffectiveMax()
	for _, c := range all {
		if c.Table != ch.Table || schemaName(c.Schema) != schemaName(ch.Schema) || c.Drafts {
			continue
		}
		keys := ch.link().KeyColumns(c.Key)
		rel := nestedRel{Child: ch, model: c, keyCols: keys, ops: effectiveOps(ch, c, keys)}
		return rel, len(rel.ops) > 0
	}
	return nestedRel{}, false
}

// effectiveOps are the declared ops the child model exposes. An update or delete needs the child's key
// (keyCols) to name the record.
func effectiveOps(ch Child, child Model, keyCols []string) []string {
	var ops []string
	for _, op := range nestedOpOrder {
		if slices.Contains(ch.Ops, op) && child.Has(op) && (op == OpCreate || len(keyCols) > 0) {
			ops = append(ops, op)
		}
	}
	return ops
}

// nestedFor are the relations the tool for op takes children for.
func (m Model) nestedFor(op string) []nestedRel {
	var out []nestedRel
	for _, r := range m.nested {
		if r.offeredOn(op) {
			out = append(out, r)
		}
	}
	return out
}

// anyRel is true when pred holds for some relation the update tool takes children for.
func (m Model) anyRel(pred func(nestedRel) bool) bool {
	return slices.ContainsFunc(m.nestedFor(OpUpdate), pred)
}

// nestedCan is true when some relation offers the op on the update tool.
func (m Model) nestedCan(op string) bool {
	return m.anyRel(func(r nestedRel) bool { return r.has(op) })
}

// nestedConfirms is true when some relation lets an update delete records of a model that asks first, so
// the update tool takes confirm.
func (m Model) nestedConfirms() bool {
	return m.anyRel(func(r nestedRel) bool { return r.has(OpDelete) && r.model.ConfirmDelete })
}

// nestedArgNames are the argument names the create or update tool owns for children: each relation, and
// confirm on an update that can delete.
func (m Model) nestedArgNames(op string) []string {
	var names []string
	for _, r := range m.nestedFor(op) {
		names = append(names, r.Field)
	}
	if op == OpUpdate && m.nestedConfirms() {
		names = append(names, confirmField)
	}
	return names
}

// parentLink says which columns the server fills in, for a description.
func (r nestedRel) parentLink() string {
	return fmt.Sprintf("The link to the parent (%s) is filled in for you, so do not send it.", joinNames(r.ForeignKey))
}
