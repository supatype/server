package txwrite

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/supatype/server/internal/modelhooks"
)

// Nested writes (phase 4, session P2): plans a gateway builds for a parent and its children, run
// against the supatype image. The fixture is an interface with its fields, the case the phase is for.

// nested creates iface and ifield and returns their descriptions. iface is readable by its owner or
// when shared, and changeable by its owner only. ifield belongs to whoever wrote it, and refuses the
// name "forbidden" on insert, standing in for a child create rule. A field's name is unique within its
// interface.
func (l *live) nested() (parent, child Table) {
	l.t.Helper()
	s := l.schema
	l.exec(
		fmt.Sprintf(`create table %s.iface (id uuid primary key default gen_random_uuid(), name text,
			shared boolean not null default false, owner uuid not null default auth.uid())`, s),
		fmt.Sprintf(`create table %s.ifield (id uuid primary key default gen_random_uuid(),
			iface_id uuid not null references %s.iface(id) on delete cascade, name text not null,
			owner uuid not null default auth.uid(), unique (iface_id, name))`, s, s),
		fmt.Sprintf(`alter table %s.iface enable row level security`, s),
		fmt.Sprintf(`alter table %s.ifield enable row level security`, s),
		fmt.Sprintf(`create policy r on %s.iface for select using (owner = auth.uid() or shared)`, s),
		fmt.Sprintf(`create policy i on %s.iface for insert with check (owner = auth.uid())`, s),
		fmt.Sprintf(`create policy u on %s.iface for update using (owner = auth.uid()) with check (owner = auth.uid())`, s),
		fmt.Sprintf(`create policy r on %s.ifield for select using (owner = auth.uid())`, s),
		fmt.Sprintf(`create policy i on %s.ifield for insert with check (owner = auth.uid() and name <> 'forbidden')`, s),
		fmt.Sprintf(`create policy u on %s.ifield for update using (owner = auth.uid()) with check (owner = auth.uid())`, s),
		fmt.Sprintf(`create policy d on %s.ifield for delete using (owner = auth.uid())`, s),
		fmt.Sprintf(`grant select, insert, update on %s.iface to authenticated`, s),
		fmt.Sprintf(`grant select, insert, update, delete on %s.ifield to authenticated`, s))
	parent = Table{Schema: s, Name: "iface", Key: []string{"id"},
		Columns:   map[string]string{"id": "uuid", "name": "text", "shared": "boolean", "owner": "uuid"},
		Returning: []string{"id", "name"}}
	child = Table{Schema: s, Name: "ifield", Key: []string{"id"},
		Columns:   map[string]string{"id": "uuid", "iface_id": "uuid", "name": "text", "owner": "uuid"},
		Returning: []string{"id", "iface_id", "name"}}
	return parent, child
}

// seedIface inserts an interface as the admin and returns its id.
func (l *live) seedIface(name, owner string, shared bool) string {
	l.t.Helper()
	return l.scalar(fmt.Sprintf(`insert into %s.iface (name, owner, shared) values ($1, $2, $3) returning id::text`, l.schema), name, owner, shared)
}

// seedField inserts a field as the admin and returns its id.
func (l *live) seedField(iface, name, owner string) string {
	l.t.Helper()
	return l.scalar(fmt.Sprintf(`insert into %s.ifield (iface_id, name, owner) values ($1, $2, $3) returning id::text`, l.schema), iface, name, owner)
}

func text(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

// createPlan is what a nested create becomes: the parent, then its children taking the foreign key from it.
func createPlan(parent, child Table, name string, fields ...string) Plan {
	kids := make([]Row, len(fields))
	for i, f := range fields {
		kids[i] = Row{Index: i, Path: fmt.Sprintf("fields.create[%d]", i), Fields: map[string]json.RawMessage{"name": text(f)},
			From: map[string]Ref{"iface_id": {Step: 0, Row: 0, Column: "id"}}}
	}
	return Plan{Steps: []Step{
		{Table: parent, Op: OpInsert, Rows: []Row{{Fields: map[string]json.RawMessage{"name": text(name)}}}},
		{Table: child, Op: OpInsert, Rows: kids},
	}}
}

// underParent names a child by its own key and the parent it must be under (spec 6, rule 2).
func underParent(parentID, childID string) map[string]string {
	return map[string]string{"id": childID, "iface_id": parentID}
}

func (l *live) run(ex *Executor, sub string, plan Plan) ([]Written, error) {
	return ex.Run(context.Background(), l.identity(sub), plan)
}

func wantAnswer(t *testing.T, err error, status int, code, path string) {
	t.Helper()
	e := answer(t, err)
	if e.Status != status || e.Code != code || e.Path != path {
		t.Fatalf("answer = %+v, want %d %s at path %q", e, status, code, path)
	}
}

// N-T3: the third child is refused by the child's own create rule: 403 naming it, and nothing is
// written, the parent included.
func TestLiveNT3ChildRefusedByItsCreateRuleRollsBackTheParent(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	ex := l.executor(l.pool(2))
	_, err := l.run(ex, alice, createPlan(parent, child, "Invoice", "a", "b", "forbidden"))
	wantAnswer(t, err, http.StatusForbidden, CodeForbidden, "fields.create[2]")
	if got := l.count(parent, "true"); got != "0" {
		t.Errorf("interfaces = %s, want the parent rolled back", got)
	}
	if got := l.count(child, "true"); got != "0" {
		t.Errorf("fields = %s, want none", got)
	}
	written, err := l.run(ex, alice, createPlan(parent, child, "Invoice", "a", "b", "c"))
	if err != nil || len(written) != 4 {
		t.Fatalf("the same call with a permitted third child: %v, %d rows, want 4", err, len(written))
	}
	if got := l.count(child, "iface_id = (select id from "+parent.Schema+".iface)"); got != "3" {
		t.Errorf("children under the new parent = %s, want 3", got)
	}
}

// N-T4: a child validator refuses the second child, which runs inside the transaction because the
// foreign key comes from the parent: 400-class answer with the child's path, no parent row left behind.
func TestLiveNT4ChildValidatorRefusalLeavesNoParent(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	validators := map[string]modelhooks.TableValidatorsView{child.Name: {"name": {Function: "v"}}}
	g := newHookRig(t, nil, validators, nil, func(w http.ResponseWriter, event string, body []byte) {
		if event == modelhooks.EventBeforeValidate && strings.Contains(string(body), `"bad"`) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"not a name"}`))
		}
	})
	ex := New(Config{Pool: l.pool(2)}, WithHooks(g.runner, nil))
	_, err := l.run(ex, alice, createPlan(parent, child, "Invoice", "ok", "bad", "fine"))
	e := answer(t, err)
	if e.Status != http.StatusUnprocessableEntity || e.Code != CodeValidation || e.Path != "fields.create[1]" || e.Field != "name" {
		t.Fatalf("answer = %+v, want the validator's 422 at fields.create[1]", e)
	}
	if got := l.count(parent, "true"); got != "0" {
		t.Errorf("interfaces = %s, want no parent left behind", got)
	}
}

// N-T5: an update or a delete that names a child of another parent, even one the caller owns and may
// change, is 404 with the child's path and changes neither parent.
func TestLiveNT5AChildOfAnotherParentIsNotFound(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	a, b := l.seedIface("A", alice, false), l.seedIface("B", alice, false)
	underB := l.seedField(b, "keep", alice)
	ex := l.executor(l.pool(2))
	for _, tc := range []struct {
		op   Op
		path string
		set  map[string]json.RawMessage
	}{
		{OpUpdate, "fields.update[0]", map[string]json.RawMessage{"name": text("hijacked")}},
		{OpDelete, "fields.delete[0]", nil},
	} {
		plan := Plan{Guard: LockGuard(parent, map[string]string{"id": a}), Steps: []Step{
			{Table: child, Op: tc.op, Rows: []Row{{Path: tc.path, Fields: tc.set, Match: underParent(a, underB)}}}}}
		_, err := l.run(ex, alice, plan)
		wantAnswer(t, err, http.StatusNotFound, CodeNotFound, tc.path)
	}
	if got := l.scalar(fmt.Sprintf(`select name || ':' || iface_id::text from %s.ifield where id = $1`, l.schema), underB); got != "keep:"+b {
		t.Errorf("child = %s, want it untouched under B", got)
	}
}

// N-T6: the caller may change the children but not the parent (decision N4): 403 with an empty path and
// no child changed. A parent the caller cannot even read is 404.
func TestLiveNT6ChildWritesNeedTheParentsUpdateRule(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	shared, hidden := l.seedIface("shared", bob, true), l.seedIface("hidden", bob, false)
	mine := l.seedField(shared, "mine", alice)
	ex := l.executor(l.pool(2))
	plan := func(p string) Plan {
		return Plan{Guard: LockGuard(parent, map[string]string{"id": p}), Steps: []Step{
			{Table: child, Op: OpUpdate, Rows: []Row{{Path: "fields.update[0]", Fields: map[string]json.RawMessage{"name": text("renamed")}, Match: underParent(shared, mine)}}}}}
	}
	_, err := l.run(ex, alice, plan(shared))
	wantAnswer(t, err, http.StatusForbidden, CodeForbidden, "")
	_, err = l.run(ex, alice, plan(hidden))
	wantAnswer(t, err, http.StatusNotFound, CodeNotFound, "")
	if got := l.scalar(fmt.Sprintf(`select name from %s.ifield where id = $1`, l.schema), mine); got != "mine" {
		t.Errorf("child name = %s, want it unchanged", got)
	}
	if _, err := l.run(ex, bob, plan(shared)); err == nil {
		t.Error("bob owns the parent but not the child, so the child update must still find nothing")
	}
}

// The no-row answer of an update or delete (design finding 3): a row the caller cannot read is 404, one
// it can read but its policy will not let it change is 403.
func TestLiveAWriteThatFindsNothingTellsHiddenFromForbidden(t *testing.T) {
	l := newLive(t)
	parent, _ := l.nested()
	shared, hidden := l.seedIface("shared", bob, true), l.seedIface("hidden", bob, false)
	ex := l.executor(l.pool(2))
	patch := map[string]json.RawMessage{"name": text("x")}
	for _, tc := range []struct {
		id     string
		status int
	}{{shared, http.StatusForbidden}, {hidden, http.StatusNotFound}, {"00000000-0000-0000-0000-000000000099", http.StatusNotFound}} {
		plan := Plan{Steps: []Step{{Table: parent, Op: OpUpdate, Rows: []Row{{Path: "p", Fields: patch, Match: map[string]string{"id": tc.id}}}}}}
		e := answer(t, func() error { _, err := l.run(ex, alice, plan); return err }())
		if e.Status != tc.status || e.Path != "p" {
			t.Errorf("update of %s: %+v, want %d at path p", tc.id, e, tc.status)
		}
	}
}

// N-T8: a hook that changes the foreign key of a child is 502 hook_invalid with the child's path, and
// nothing is written. A hook that leaves it alone, or changes another column, is honoured.
func TestLiveNT8AHookMayNotMoveAChildToAnotherParent(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	other := l.seedIface("other", alice, false)
	for name, reply := range map[string]string{
		"changes": `{"rows":[{"iface_id":"` + other + `","name":"x"}]}`,
		"drops":   `{"rows":[{"name":"x"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			l := l.sub(t)
			g := newHookRig(t, beforeOn(child.Name, 0), nil, nil, func(w http.ResponseWriter, _ string, _ []byte) { _, _ = w.Write([]byte(reply)) })
			ex := New(Config{Pool: l.pool(2)}, WithHooks(g.runner, nil))
			_, err := l.run(ex, alice, createPlan(parent, child, "Invoice", "x"))
			wantAnswer(t, err, http.StatusBadGateway, CodeHookInvalid, "fields.create[0]")
			if got := l.count(parent, "name = 'Invoice'"); got != "0" {
				t.Errorf("interfaces = %s, want the call rolled back", got)
			}
		})
	}
	t.Run("a hook that leaves the key alone", func(t *testing.T) {
		l := l.sub(t)
		g := newHookRig(t, beforeOn(child.Name, 0), nil, nil, func(w http.ResponseWriter, _ string, body []byte) {
			var in struct{ Rows []map[string]json.RawMessage }
			_ = json.Unmarshal(body, &in)
			in.Rows[0]["name"] = text("renamed by hook")
			out, _ := json.Marshal(in)
			_, _ = w.Write(out)
		})
		ex := New(Config{Pool: l.pool(2)}, WithHooks(g.runner, nil))
		written, err := l.run(ex, alice, createPlan(parent, child, "Invoice", "x"))
		if err != nil || field(t, written[1].Record, "name") != "renamed by hook" {
			t.Fatalf("err = %v, written = %v, want the hook's rename", err, written)
		}
	})
}

// N-T11: one call deletes a field holding a unique name and creates another with the same name. The
// plan puts the delete first, and the call starts with a delete (nothing in Run assumes an insert).
func TestLiveNT11ADeletedNameCanBeReusedInTheSameCall(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	p := l.seedIface("P", alice, false)
	old := l.seedField(p, "dup", alice)
	ex := l.executor(l.pool(2))
	plan := func(deleteFirst bool) Plan {
		del := Step{Table: child, Op: OpDelete, Rows: []Row{{Path: "fields.delete[0]", Match: underParent(p, old)}}}
		add := Step{Table: child, Op: OpInsert, Rows: []Row{{Path: "fields.create[0]",
			Fields: map[string]json.RawMessage{"name": text("dup"), "iface_id": text(p)}}}}
		steps := []Step{del, add}
		if !deleteFirst {
			steps = []Step{add, del}
		}
		return Plan{Guard: LockGuard(parent, map[string]string{"id": p}), Steps: steps}
	}
	_, err := l.run(ex, alice, plan(false))
	wantAnswer(t, err, http.StatusConflict, CodeConflict, "fields.create[0]")
	written, err := l.run(ex, alice, plan(true))
	if err != nil {
		t.Fatal(err)
	}
	if field(t, written[0].Record, "id") != old {
		t.Errorf("the delete answered %s, want the key of the removed field %s", written[0].Record, old)
	}
	if got := l.count(child, "name = 'dup' and id <> '"+old+"'"); got != "1" || l.count(child, "id = '"+old+"'") != "0" {
		t.Errorf("fields after the call: new = %s, old = %s, want the old one gone and one new", got, l.count(child, "id = '"+old+"'"))
	}
}

// A delete the caller's policy refuses (a row it can read) is 403, one it cannot read is 404, and a
// plan that gives a delete fields is refused before anything is sent.
func TestLiveADeleteIsRefusedByThePolicyAndByThePlan(t *testing.T) {
	l := newLive(t)
	_, child := l.nested()
	p := l.seedIface("P", alice, false)
	mine, theirs := l.seedField(p, "mine", alice), l.seedField(p, "theirs", bob)
	ex := l.executor(l.pool(2))
	del := func(id string) Plan {
		return Plan{Steps: []Step{{Table: child, Op: OpDelete, Rows: []Row{{Path: "d", Match: map[string]string{"id": id}}}}}}
	}
	_, err := l.run(ex, alice, del(theirs))
	wantAnswer(t, err, http.StatusNotFound, CodeNotFound, "d")
	l.exec(fmt.Sprintf(`revoke delete on %s.ifield from authenticated`, l.schema))
	_, err = l.run(ex, alice, del(mine))
	wantAnswer(t, err, http.StatusForbidden, CodeForbidden, "d")
	bad := del(mine)
	bad.Steps[0].Rows[0].Fields = map[string]json.RawMessage{"name": text("x")}
	_, err = l.run(ex, alice, bad)
	wantAnswer(t, err, http.StatusBadRequest, CodeInvalidInput, "")
}

// Before hooks and validators of a delete are the ones REST runs for a DELETE: the hook is called once
// per row with the delete operation and the filter that aims at it, and its refusal stops the call.
func TestLiveADeletesBeforeHookSeesTheFilterAndCanRefuse(t *testing.T) {
	l := newLive(t)
	_, child := l.nested()
	p := l.seedIface("P", alice, false)
	one, two := l.seedField(p, "one", alice), l.seedField(p, "two", alice)
	hooks := map[string]modelhooks.TableHooksView{child.Name: {modelhooks.EventBeforeDelete: {Function: "d"}}}
	refuse := false
	g := newHookRig(t, hooks, nil, nil, func(w http.ResponseWriter, _ string, _ []byte) {
		if refuse {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"why":"kept"}`))
		}
	})
	ex := New(Config{Pool: l.pool(2)}, WithHooks(g.runner, nil))
	plan := Plan{Steps: []Step{{Table: child, Op: OpDelete, Rows: []Row{
		{Path: "fields.delete[0]", Match: underParent(p, one)}, {Path: "fields.delete[1]", Match: underParent(p, two)}}}}}
	refuse = true
	_, err := l.run(ex, alice, plan)
	e := answer(t, err)
	if e.Status != http.StatusConflict || e.Code != CodeRefused || e.Path != "fields.delete[0]" {
		t.Fatalf("answer = %+v, want the hook's 409 at fields.delete[0]", e)
	}
	if got := l.count(child, "true"); got != "2" {
		t.Errorf("fields = %s, want the refused call to delete nothing", got)
	}
	refuse = false
	if _, err := l.run(ex, alice, plan); err != nil {
		t.Fatal(err)
	}
	bodies := g.bodies(modelhooks.EventBeforeDelete)
	if len(bodies) < 3 || !strings.Contains(strings.Join(bodies, " "), `"operation":"delete"`) || !strings.Contains(strings.Join(bodies, " "), "id=eq."+two) {
		t.Errorf("before delete calls = %v, want a call per row with operation delete and the id filter", bodies)
	}
}

// versionedParent makes iface history-only versioned the way the schema engine does for a model with
// versions and no drafts: an AFTER INSERT OR UPDATE row trigger that records to_jsonb(NEW) as a new
// version. The child declares no versions.
func (l *live) versionedParent() {
	l.exec(
		fmt.Sprintf(`create table %s.iface_versions (version bigserial primary key, record_id uuid not null, snapshot jsonb not null)`, l.schema),
		fmt.Sprintf(`create function %s.iface_record_version() returns trigger language plpgsql security definer set search_path = '' as
			$$ begin insert into %s.iface_versions (record_id, snapshot) values (new.id, to_jsonb(new)); return new; end $$`, l.schema, l.schema),
		fmt.Sprintf(`create trigger iface_version after insert or update on %s.iface for each row execute function %s.iface_record_version()`, l.schema, l.schema))
}

// N-T14: an update of a history-only versioned parent with fields and children writes exactly one new
// version of the parent, and none for the children, which declare no versions.
func TestLiveNT14AVersionedParentGetsOneVersionPerCall(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	l.versionedParent()
	p := l.seedIface("v1", alice, false)
	gone := l.seedField(p, "gone", alice)
	kept := l.seedField(p, "kept", alice)
	versions := func() string { return l.count(Table{Schema: l.schema, Name: "iface_versions"}, "record_id = '"+p+"'") }
	if got := versions(); got != "1" {
		t.Fatalf("versions before = %s, want the seeding insert's one", got)
	}
	plan := Plan{Guard: LockGuard(parent, map[string]string{"id": p}), Steps: []Step{
		{Table: parent, Op: OpUpdate, Rows: []Row{{Fields: map[string]json.RawMessage{"name": text("v2")}, Match: map[string]string{"id": p}}}},
		{Table: child, Op: OpDelete, Rows: []Row{{Path: "fields.delete[0]", Match: underParent(p, gone)}}},
		{Table: child, Op: OpUpdate, Rows: []Row{{Path: "fields.update[0]", Fields: map[string]json.RawMessage{"name": text("kept2")}, Match: underParent(p, kept)}}},
		{Table: child, Op: OpInsert, Rows: []Row{{Path: "fields.create[0]", Fields: map[string]json.RawMessage{"name": text("new"), "iface_id": text(p)}}}},
	}}
	if _, err := l.run(l.executor(l.pool(2)), alice, plan); err != nil {
		t.Fatal(err)
	}
	if got := versions(); got != "2" {
		t.Errorf("versions after = %s, want exactly one new version of the parent", got)
	}
	if got := l.scalar(fmt.Sprintf(`select snapshot->>'name' from %s.iface_versions where record_id = $1 order by version desc limit 1`, l.schema), p); got != "v2" {
		t.Errorf("latest version holds name %s, want v2", got)
	}
}

// N-T18: a child's hook runs inside the transaction, where the new parent row is locked and not yet
// visible. A hook that tries to write a row that needs that parent waits for our transaction, and with
// a lock timeout it gives up and the call answers 503 well inside its budget, rolled back.
func TestLiveNT18AChildHookThatNeedsTheNewParentCannotHangTheCall(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	hooks := beforeOn(child.Name, 3000)
	g := newHookRig(t, hooks, nil, nil, func(w http.ResponseWriter, _ string, body []byte) {
		var in struct {
			Rows []struct {
				Iface string `json:"iface_id"`
			}
		}
		_ = json.Unmarshal(body, &in)
		conn, err := pgx.Connect(context.Background(), l.adminDS)
		if err != nil || len(in.Rows) == 0 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		defer func() { _ = conn.Close(context.Background()) }()
		// REST would insert a row that references the parent this call has only just created.
		if _, err = conn.Exec(context.Background(), `set lock_timeout = '1s'`); err == nil {
			_, err = conn.Exec(context.Background(), fmt.Sprintf(`insert into %s.ifield (iface_id, name, owner) values ($1, 'from hook', $2)`, l.schema), in.Rows[0].Iface, alice)
		}
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	ex := New(Config{Pool: l.pool(2), Budget: Budget{Total: 8 * time.Second}}, WithHooks(g.runner, nil))
	start := time.Now()
	_, err := l.run(ex, alice, createPlan(parent, child, "Invoice", "x"))
	if e := answer(t, err); e.Status != http.StatusServiceUnavailable {
		t.Fatalf("answer = %+v, want 503", e)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %s: the hook's wait on our lock must be bounded", took)
	}
	if l.count(parent, "true") != "0" || l.count(child, "true") != "0" {
		t.Error("the call left rows behind")
	}
}

// afterOnAll is the after hook map of both tables of the nested fixture.
func afterOnAll(tables ...string) map[string]modelhooks.TableHooksView {
	out := map[string]modelhooks.TableHooksView{}
	for _, t := range tables {
		out[t] = modelhooks.TableHooksView{modelhooks.EventAfterChange: {Function: "react"}, modelhooks.EventAfterDelete: {Function: "gone"}}
	}
	return out
}

// N-T19, request path: with no change log the call fires after hooks itself, once per step for inserts
// and updates and once per row for deletes, and only after the commit.
func TestLiveNT19AfterHooksFireOncePerWrittenRow(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	p := l.seedIface("P", alice, false)
	gone1, gone2 := l.seedField(p, "g1", alice), l.seedField(p, "g2", alice)
	g := newHookRig(t, afterOnAll(parent.Name, child.Name), nil, nil, nil)
	ex := New(Config{Pool: l.pool(2)}, WithHooks(g.runner, nil))
	plan := Plan{Guard: LockGuard(parent, map[string]string{"id": p}), Steps: []Step{
		{Table: child, Op: OpDelete, Rows: []Row{{Match: underParent(p, gone1)}, {Match: underParent(p, gone2)}}},
		{Table: child, Op: OpInsert, Rows: []Row{
			{Fields: map[string]json.RawMessage{"name": text("a"), "iface_id": text(p)}},
			{Fields: map[string]json.RawMessage{"name": text("b"), "iface_id": text(p)}}}},
	}}
	if _, err := l.run(ex, alice, plan); err != nil {
		t.Fatal(err)
	}
	if err := ex.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := g.count(modelhooks.EventAfterDelete); n != 2 {
		t.Errorf("after delete hooks = %d, want one per deleted row", n)
	}
	inserts := g.bodies(modelhooks.EventAfterChange)
	if len(inserts) != 1 || !strings.Contains(inserts[0], `"operation":"insert"`) {
		t.Errorf("after change hooks = %v, want one insert call for the step", inserts)
	}
}

// N-T19, change log on: the listener delivers each written row, so the call fires nothing itself and
// marks nothing, and the transaction is stamped with the caller as the actor.
func TestLiveNT19WithTheChangeLogOnTheCallDeliversNothingAndNamesTheActor(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	l.exec(fmt.Sprintf(`create table %s.actor_log (sub uuid)`, l.schema),
		fmt.Sprintf(`grant insert on %s.actor_log to authenticated`, l.schema),
		fmt.Sprintf(`create or replace function auth.emit_hook_actor() returns void language sql security invoker as
			$$ insert into %s.actor_log values (auth.uid()) $$`, l.schema))
	t.Cleanup(func() { l.exec(`drop function if exists auth.emit_hook_actor()`) })
	after := &modelhooks.AfterRows{
		Marks: modelhooks.NewRequestPathMarks("secret-secret-secret-secret-secret"),
		Shapes: func(*http.Request) modelhooks.ShapeFunc {
			return func(string) (modelhooks.TableShape, bool) {
				return modelhooks.TableShape{PrimaryKey: []string{"id"}}, true
			}
		},
		ChangeLogActive: func() bool { return true },
	}
	g := newHookRig(t, afterOnAll(parent.Name, child.Name), nil, after, nil)
	ex := New(Config{Pool: l.pool(2)}, WithHooks(g.runner, after))
	if _, err := l.run(ex, alice, createPlan(parent, child, "Invoice", "a", "b", "c")); err != nil {
		t.Fatal(err)
	}
	if err := ex.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := g.count(modelhooks.EventAfterChange); n != 0 {
		t.Errorf("after hooks fired by the call = %d, want none: the change log delivers each row", n)
	}
	if got := l.scalar(fmt.Sprintf(`select string_agg(sub::text, ',') from %s.actor_log`, l.schema)); got != alice {
		t.Errorf("actor log = %q, want one stamp naming the caller", got)
	}
}

// A hook may not move a child to another parent on the update path either: an insert carries the
// foreign key in Fields and an update names it only in Match, and both pin it.
func TestLiveAHookMayNotMoveAChildOnTheUpdatePath(t *testing.T) {
	l := newLive(t)
	parent, child := l.nested()
	p := l.seedIface("P", alice, false)
	other := l.seedIface("other", alice, false)
	old := l.seedField(p, "old", alice)
	pin := map[string]string{"iface_id": p}
	insert := Step{Table: child, Op: OpInsert, Rows: []Row{{Path: "fields.create[0]", Pinned: pin,
		Fields: map[string]json.RawMessage{"name": text("new"), "iface_id": text(p)}}}}
	update := Step{Table: child, Op: OpUpdate, Rows: []Row{{Path: "fields.update[0]", Pinned: pin,
		Match: underParent(p, old), Fields: map[string]json.RawMessage{"name": text("renamed")}}}}
	guard := LockGuard(parent, map[string]string{"id": p})
	cases := map[string]struct {
		step  Step
		reply string
	}{
		"insert changes": {insert, `{"rows":[{"iface_id":"` + other + `","name":"x"}]}`},
		"insert drops":   {insert, `{"rows":[{"name":"x"}]}`},
		"update adds":    {update, `{"patch":{"iface_id":"` + other + `","name":"x"}}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			l := l.sub(t)
			g := newHookRig(t, beforeOn(child.Name, 0), nil, nil, func(w http.ResponseWriter, _ string, _ []byte) { _, _ = w.Write([]byte(c.reply)) })
			ex := New(Config{Pool: l.pool(2)}, WithHooks(g.runner, nil))
			_, err := l.run(ex, alice, Plan{Guard: guard, Steps: []Step{c.step}})
			wantAnswer(t, err, http.StatusBadGateway, CodeHookInvalid, c.step.Rows[0].Path)
		})
	}
}
