package appmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// nestedPrefix is where a create or update that carries children is posted, followed by the table.
const nestedPrefix = "/app-mcp/nested/"

// nestedOps is what one relation of a call does to its children, as the gateway takes it (spec 5.1).
type nestedOps struct {
	Create []json.RawMessage `json:"create,omitempty"`
	Update []json.RawMessage `json:"update,omitempty"`
	Delete []json.RawMessage `json:"delete,omitempty"`
}

func (o nestedOps) count() int { return len(o.Create) + len(o.Update) + len(o.Delete) }

// relInput is one relation's part of a call, once checked against its child model.
type relInput struct {
	rel nestedRel
	ops nestedOps
}

// nestedInput is the children a call carries.
type nestedInput struct{ rels []relInput }

func (in nestedInput) count() int {
	n := 0
	for _, r := range in.rels {
		n += r.ops.count()
	}
	return n
}

// splitNested separates the children arguments of a create or update from the rest. It returns the
// arguments without them, and the children checked against their models: nil when the call carries none,
// so the call runs as it always did. A model with no children declared owns no such argument names, so one
// sent is the unknown argument it was before.
func (m Model) splitNested(a toolArgs, op string) (toolArgs, *nestedInput, error) {
	rels := m.nestedFor(op)
	if len(rels) == 0 {
		return a, nil, nil
	}
	in := nestedInput{}
	for _, rel := range rels {
		raw, ok := a[rel.Field]
		if !ok {
			continue
		}
		ops, err := rel.read(raw, op)
		if err != nil {
			return nil, nil, err
		}
		in.rels = append(in.rels, relInput{rel: rel, ops: ops})
	}
	plain := a.without(m.nestedArgNames(op)...)
	if in.count() == 0 {
		return plain, nil, nil
	}
	return plain, &in, nil
}

// read checks one relation's argument: a list of new records on a create, an object of create, update and
// delete lists on an update. Every error names the path of what is wrong.
func (r nestedRel) read(raw json.RawMessage, op string) (nestedOps, error) {
	var ops nestedOps
	var err error
	if op == OpCreate {
		ops.Create, err = r.checkList(r.Field, raw, r.checkCreate())
		return ops, r.withinMax(ops, err)
	}
	var lists toolArgs
	if json.Unmarshal(raw, &lists) != nil || lists == nil {
		return ops, fmt.Errorf("%s must be an object with %s lists", r.Field, strings.Join(r.ops, ", "))
	}
	if err := lists.only(slices.Clone(r.ops)...); err != nil {
		return ops, fmt.Errorf("%s: %w", r.Field, err)
	}
	for _, step := range []struct {
		name  string
		check func(toolArgs) (json.RawMessage, error)
		into  *[]json.RawMessage
	}{{OpCreate, r.checkCreate(), &ops.Create}, {OpUpdate, r.checkUpdate(), &ops.Update}, {OpDelete, r.checkDelete, &ops.Delete}} {
		if list, ok := lists[step.name]; ok {
			if *step.into, err = r.checkList(r.Field+"."+step.name, list, step.check); err != nil {
				return ops, err
			}
		}
	}
	return ops, r.withinMax(ops, nil)
}

func (r nestedRel) withinMax(ops nestedOps, err error) error {
	if err == nil && ops.count() > r.Max {
		return fmt.Errorf("%s: at most %d %s in one call, got %d", r.Field, r.Max, r.records(), ops.count())
	}
	return err
}

// checkList reads a list of objects and checks each one, naming the entry that fails as path[i].
func (r nestedRel) checkList(path string, raw json.RawMessage, check func(toolArgs) (json.RawMessage, error)) ([]json.RawMessage, error) {
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("%s must be a list", path)
	}
	out := make([]json.RawMessage, len(list))
	for i, entry := range list {
		var rec toolArgs
		if json.Unmarshal(entry, &rec) != nil || rec == nil {
			return nil, fmt.Errorf("%s[%d]: each entry must be an object", path, i)
		}
		body, err := check(rec)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", path, i, err)
		}
		out[i] = body
	}
	return out, nil
}

// noForeignKey refuses the columns the server fills from the parent: a child cannot be pointed at another
// parent from inside this one.
func (r nestedRel) noForeignKey(rec toolArgs) error {
	for _, col := range r.ForeignKey {
		if _, sent := rec[col]; sent {
			return fmt.Errorf("%s links the record to its parent and is filled in for you: leave it out", col)
		}
	}
	return nil
}

// checkCreate is the check of one record to create. The fields it takes are read once, not per record.
func (r nestedRel) checkCreate() func(toolArgs) (json.RawMessage, error) {
	fields := r.createFields()
	return func(rec toolArgs) (json.RawMessage, error) {
		if err := r.noForeignKey(rec); err != nil {
			return nil, err
		}
		if err := unknownFields(r.model, rec, fields, false); err != nil {
			return nil, err
		}
		return writeBody(fields, rec, true)
	}
}

// checkUpdate is the check of one record to update: it keeps the child's key and the fields to change,
// which must be at least one.
func (r nestedRel) checkUpdate() func(toolArgs) (json.RawMessage, error) {
	fields := r.updateFields()
	return func(rec toolArgs) (json.RawMessage, error) {
		if err := r.noForeignKey(rec); err != nil {
			return nil, err
		}
		if err := unknownFields(r.model, rec, fields, true); err != nil {
			return nil, err
		}
		key, err := keyArgs(r.keyCols, rec)
		if err != nil {
			return nil, err
		}
		changes, err := writeFields(fields, rec, false)
		if err != nil {
			return nil, err
		}
		maps.Copy(changes, key)
		return json.Marshal(changes)
	}
}

// checkDelete keeps the child's key and nothing else.
func (r nestedRel) checkDelete(rec toolArgs) (json.RawMessage, error) {
	if err := r.noForeignKey(rec); err != nil {
		return nil, err
	}
	if err := rec.only(r.keyCols...); err != nil {
		return nil, err
	}
	key, err := keyArgs(r.keyCols, rec)
	if err != nil {
		return nil, err
	}
	return json.Marshal(key)
}

// keyArgs are the key columns cols as the call gave them, each checked to be a usable value. With no
// column there is nothing to name a record by, and a request that named none would touch every row.
func keyArgs(cols []string, a toolArgs) (map[string]json.RawMessage, error) {
	if len(cols) == 0 {
		return nil, errors.New("there is no key column to address a single record")
	}
	key := make(map[string]json.RawMessage, len(cols))
	for _, col := range cols {
		if _, err := a.scalar(col); err != nil {
			return nil, err
		}
		key[col] = a[col]
	}
	return key, nil
}

// nestedRequest is the body of the gateway's nested route (spec 5.1).
type nestedRequest struct {
	Op       string                     `json:"op"`
	Key      map[string]json.RawMessage `json:"key,omitempty"`
	Record   json.RawMessage            `json:"record"`
	Children map[string]nestedOps       `json:"children"`
}

// nestedRecord is the parent's own fields. An update that changes only children sends none.
func nestedRecord(m Model, op string, plain toolArgs) (json.RawMessage, error) {
	if op == OpCreate {
		return writeBody(m.CreateFields(), plain, true)
	}
	for _, f := range m.UpdateFields() {
		if _, given := plain[f.Name]; given {
			return writeBody(m.UpdateFields(), plain, false)
		}
	}
	return json.RawMessage(`{}`), nil
}

func nestedRequestBody(m Model, op string, plain toolArgs, in nestedInput) ([]byte, error) {
	record, err := nestedRecord(m, op, plain)
	if err != nil {
		return nil, err
	}
	req := nestedRequest{Op: op, Record: record, Children: map[string]nestedOps{}}
	if op == OpUpdate {
		if req.Key, err = keyArgs(m.Key, plain); err != nil {
			return nil, err
		}
	}
	for _, r := range in.rels {
		if r.ops.count() > 0 {
			req.Children[r.rel.Field] = r.ops
		}
	}
	return json.Marshal(req)
}

// runNested sends a create or update that carries children to the gateway as one transaction, once the
// person has agreed to any deletes. orig is every argument the call came with, which a confirmation is
// bound to; plain is the parent's own.
func runNested(ctx context.Context, ts toolSet, c mcpserver.Caller, m Model, op string, orig, plain toolArgs, in nestedInput) (any, error) {
	body, err := nestedRequestBody(m, op, plain, in)
	if err != nil {
		return nil, err
	}
	if done, err := confirmChildDeletes(ctx, ts, c, m, orig, in); done != nil || err != nil {
		return done, err
	}
	resp, err := ts.gw.nested(ctx, c, m, body)
	if err != nil {
		return nil, err
	}
	return nestedAnswer(m, in, resp.Body)
}

// confirmChildDeletes asks once for the whole call when it deletes records of a model that asks first. A
// non-nil answer ends the call: the person said no.
func confirmChildDeletes(ctx context.Context, ts toolSet, c mcpserver.Caller, m Model, orig toolArgs, in nestedInput) (any, error) {
	var parts []string
	for _, r := range in.rels {
		if n := len(r.ops.Delete); n > 0 && r.rel.model.ConfirmDelete {
			parts = append(parts, r.rel.count(n))
		}
	}
	if len(parts) == 0 {
		return nil, nil
	}
	key, err := keyValues(m, orig)
	if err != nil {
		return nil, err
	}
	of := m.Model + " " + keyText(m, key)
	outcome, err := ts.confirm(ctx, c, m.tool("update"), orig, "Delete "+strings.Join(parts, " and ")+" of "+of+"?")
	if err != nil {
		return nil, err
	}
	if outcome == confirmDeclined {
		return declined("the update of " + of + ", with its deletes"), nil
	}
	return nil, nil
}

func keyText(m Model, key map[string]string) string {
	parts := make([]string, len(m.Key))
	for i, col := range m.Key {
		parts[i] = key[col]
	}
	return strings.Join(parts, " ")
}

// nestedAnswer is the parent and, per relation the call carried, what became of its children. The records
// are written when the gateway answers, so an answer over the cap is a note and not an error.
func nestedAnswer(m Model, in nestedInput, body []byte) (any, error) {
	var ans struct {
		Record   json.RawMessage            `json:"record"`
		Children map[string]json.RawMessage `json:"children"`
	}
	if err := json.Unmarshal(body, &ans); err != nil {
		return nil, fmt.Errorf("the gateway's answer was not readable: check with %s_get before sending the call again", m.Prefix())
	}
	out := map[string]json.RawMessage{}
	if len(ans.Record) > 0 {
		out["record"] = ans.Record
	}
	for _, r := range in.rels {
		if got, ok := ans.Children[r.rel.Field]; ok {
			out[r.rel.Field] = got
		} else {
			out[r.rel.Field] = json.RawMessage(`{"created":[],"updated":[],"deleted":[]}`)
		}
	}
	if text, err := json.Marshal(out); err == nil && len(text) > maxOutputBytes {
		return bulkNote{fmt.Sprintf("Done: the write was committed. The records are not shown because the answer is over the %d byte cap: read them with %s_get and the child models' list tools.",
			maxOutputBytes, m.Prefix())}, nil
	}
	return out, nil
}

// nested sends a create or update that carries children to the gateway's nested route for the model's table,
// as the caller.
func (g gatewayClient) nested(ctx context.Context, c mcpserver.Caller, m Model, body []byte) (mcpserver.UpstreamResponse, error) {
	return g.send(ctx, c, http.MethodPost, nestedPrefix+url.PathEscape(m.Table), body, http.Header{})
}
