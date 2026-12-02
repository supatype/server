package txwrite

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/supatype/server/internal/modelhooks"
)

// The write path's live tests share the gating of live_helpers_test.go: a Postgres from the supatype
// image, Docker only.

var tableSeq int

// task creates a table of tasks owned by their writer (the owner column defaults to auth.uid()),
// readable and writable only by the owner, and returns its description. extra is more DDL, with %s for
// the table's qualified name.
func (l *live) task(extra ...string) Table {
	l.t.Helper()
	tableSeq++
	name := fmt.Sprintf("task%d", tableSeq)
	q := l.schema + "." + name
	l.exec(
		fmt.Sprintf(`create table %s (
			id uuid primary key default gen_random_uuid(),
			external_id text not null unique,
			owner uuid not null default auth.uid(),
			title text,
			status text not null default 'open',
			points integer,
			big bigint,
			amount numeric(20,6),
			secret text)`, q),
		fmt.Sprintf(`alter table %s enable row level security`, q),
		fmt.Sprintf(`create policy r on %s for select using (owner = auth.uid())`, q),
		fmt.Sprintf(`create policy i on %s for insert with check (owner = auth.uid())`, q),
		fmt.Sprintf(`create policy u on %s for update using (owner = auth.uid()) with check (owner = auth.uid())`, q),
		fmt.Sprintf(`grant select, insert, update on %s to authenticated`, q))
	for _, ddl := range extra {
		l.exec(strings.ReplaceAll(ddl, "%s", q))
	}
	return Table{
		Schema: l.schema, Name: name, Key: []string{"id"}, UpsertKey: "external_id",
		Returning: []string{"id", "external_id", "title", "status", "points", "big", "amount"},
	}
}

func records(t *testing.T, recs ...string) []map[string]json.RawMessage {
	t.Helper()
	out := make([]map[string]json.RawMessage, len(recs))
	for i, r := range recs {
		if err := json.Unmarshal([]byte(r), &out[i]); err != nil {
			t.Fatalf("record %d %q: %v", i, r, err)
		}
	}
	return out
}

func (l *live) upsert(ex *Executor, sub string, tbl Table, recs ...string) ([]UpsertResult, error) {
	l.t.Helper()
	return ex.Upsert(context.Background(), UpsertCall{Identity: l.identity(sub), Table: tbl, Records: records(l.t, recs...)})
}

func (l *live) mustUpsert(ex *Executor, sub string, tbl Table, recs ...string) []UpsertResult {
	l.t.Helper()
	res, err := l.upsert(ex, sub, tbl, recs...)
	if err != nil {
		l.t.Fatalf("Upsert: %v", err)
	}
	return res
}

func (l *live) count(tbl Table, where string) string {
	l.t.Helper()
	return l.scalar(fmt.Sprintf(`select count(*) from %s.%s where %s`, tbl.Schema, tbl.Name, where))
}

func field(t *testing.T, rec json.RawMessage, name string) string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(rec, &m); err != nil {
		t.Fatal(err)
	}
	return strings.Trim(string(m[name]), `"`)
}

// Mixed inserts and updates: outcomes in request order, an update leaves the columns it does not name,
// and an insert that names fewer fields takes the column default, not NULL (T28).
func TestLiveUpsertCreatesAndUpdatesInRequestOrder(t *testing.T) {
	l := newLive(t)
	ex := l.executor(l.pool(2))
	tbl := l.task()
	l.mustUpsert(ex, alice, tbl, `{"external_id":"a","title":"A","status":"done","points":1}`)

	res := l.mustUpsert(ex, alice, tbl,
		`{"external_id":"new1","title":"N1"}`,
		`{"external_id":"a","title":"A2"}`,
		`{"external_id":"new2","points":7,"status":"blocked"}`)
	want := []string{OutcomeCreated, OutcomeUpdated, OutcomeCreated}
	for i, r := range res {
		if r.Outcome != want[i] {
			t.Errorf("record %d outcome = %s, want %s", i, r.Outcome, want[i])
		}
	}
	if got := field(t, res[0].Record, "status"); got != "open" {
		t.Errorf("T28: an insert that did not name status got %q, want the column default open", got)
	}
	if got := field(t, res[2].Record, "title"); got != "null" {
		t.Errorf("an insert that did not name title got %q, want null", got)
	}
	if res[1].Key != "a" || field(t, res[1].Record, "title") != "A2" || field(t, res[1].Record, "status") != "done" || field(t, res[1].Record, "points") != "1" {
		t.Errorf("update record = %s: want the new title and the old status and points", res[1].Record)
	}
	if got := l.count(tbl, "true"); got != "3" {
		t.Errorf("rows = %s, want 3", got)
	}
	if got := l.scalar(fmt.Sprintf(`select owner::text from %s.%s where external_id = 'new1'`, tbl.Schema, tbl.Name)); got != alice {
		t.Errorf("owner = %s, want the caller: the insert ran as authenticated", got)
	}
}

// T27: a bigint above 2^53 and a numeric(20,6) keep every digit in the returned record.
func TestLiveT27KeepsEveryDigit(t *testing.T) {
	l := newLive(t)
	ex := l.executor(l.pool(2))
	tbl := l.task()
	res := l.mustUpsert(ex, alice, tbl, `{"external_id":"d","big":9007199254740993,"amount":12345678901234.123456}`)
	if got := field(t, res[0].Record, "big"); got != "9007199254740993" {
		t.Errorf("big = %s", got)
	}
	if got := field(t, res[0].Record, "amount"); got != "12345678901234.123456" {
		t.Errorf("amount = %s", got)
	}
}

// T6: a bulk update that sets a column the caller can read but not write is 403 with the key, and the
// table is unchanged.
func TestLiveT6UpdateOfAColumnTheCallerMayNotWrite(t *testing.T) {
	l := newLive(t)
	ex := l.executor(l.pool(2))
	tbl := l.task(`revoke update on %s from authenticated`, `grant update (status, points) on %s to authenticated`)
	l.mustUpsert(ex, alice, tbl, `{"external_id":"a","title":"keep","points":1}`)

	_, err := l.upsert(ex, alice, tbl, `{"external_id":"b","title":"x"}`, `{"external_id":"a","title":"changed"}`)
	if e := answer(t, err); e.Status != http.StatusForbidden || e.Code != CodeForbidden || e.Key != "a" {
		t.Fatalf("answer = %+v, want 403 forbidden for key a", e)
	}
	if got := l.count(tbl, "title = 'keep'"); got != "1" {
		t.Errorf("the row changed")
	}
	if got := l.count(tbl, "external_id = 'b'"); got != "0" {
		t.Errorf("the insert before the failing update was not rolled back")
	}
}

// T7: a row the caller can SELECT but whose UPDATE policy refuses them is 403 forbidden, never the 409
// a FOR UPDATE classification would give.
func TestLiveT7ARowTheUpdatePolicyHidesIs403Not409(t *testing.T) {
	l := newLive(t)
	ex := l.executor(l.pool(2))
	tbl := l.task(`drop policy r on %s`, `create policy r on %s for select using (true)`)
	l.mustUpsert(ex, bob, tbl, `{"external_id":"bobs","title":"bob"}`)

	_, err := l.upsert(ex, alice, tbl, `{"external_id":"bobs","title":"mine now"}`)
	if e := answer(t, err); e.Status != http.StatusForbidden || e.Key != "bobs" {
		t.Fatalf("answer = %+v, want 403 for key bobs", e)
	}
	if got := l.count(tbl, "title = 'bob'"); got != "1" {
		t.Errorf("bob's row changed")
	}
}

// A key that exists but that the caller cannot see is a conflict (the insert raises unique_violation),
// and nothing is written.
func TestLiveAHiddenExistingKeyIsAConflict(t *testing.T) {
	l := newLive(t)
	ex := l.executor(l.pool(2))
	tbl := l.task()
	l.mustUpsert(ex, bob, tbl, `{"external_id":"bobs","title":"bob"}`)

	_, err := l.upsert(ex, alice, tbl, `{"external_id":"fresh","title":"f"}`, `{"external_id":"bobs","title":"mine"}`)
	e := answer(t, err)
	if e.Status != http.StatusConflict || e.Code != CodeConflict || e.Key != "bobs" || e.Constraint != "" {
		t.Fatalf("answer = %+v, want a plain 409 conflict for bobs", e)
	}
	if got := l.count(tbl, "external_id = 'fresh'"); got != "0" {
		t.Errorf("the other record was written")
	}
}

// A unique violation on another constraint names it, and never prints the value.
func TestLiveAConflictOnAnotherConstraintNamesIt(t *testing.T) {
	l := newLive(t)
	ex := l.executor(l.pool(2))
	tbl := l.task(`create unique index title_once on %s (title)`)
	l.mustUpsert(ex, alice, tbl, `{"external_id":"a","title":"same"}`)
	_, err := l.upsert(ex, alice, tbl, `{"external_id":"b","title":"same"}`)
	e := answer(t, err)
	if e.Status != http.StatusConflict || e.Constraint != "title_once" || strings.Contains(e.Message+e.Constraint, "same") {
		t.Fatalf("answer = %+v, want 409 naming title_once and no value", e)
	}
}

// T13: a uuid in two cases and an integer written two ways are the same key to Postgres, refused as a
// duplicate before any hook is called.
func TestLiveT13KeysAreComparedAsPostgresComparesThem(t *testing.T) {
	l := newLive(t)
	hooks := newHookRig(t, beforeOn("never", 0), nil, nil, nil)
	ex := New(Config{Pool: l.pool(2)}, WithHooks(hooks.runner, nil))
	uuidTbl := l.task(`alter table %s add column ref uuid unique`)
	uuidTbl.UpsertKey = "ref"
	intTbl := l.task(`alter table %s add column n integer unique`)
	intTbl.UpsertKey = "n"
	for name, tc := range map[string]struct {
		tbl  Table
		recs []string
	}{
		"uuid case":   {uuidTbl, []string{`{"external_id":"1","ref":"ABCDEF00-0000-0000-0000-000000000001"}`, `{"external_id":"2","ref":"abcdef00-0000-0000-0000-000000000001"}`}},
		"int forms":   {intTbl, []string{`{"external_id":"1","n":1}`, `{"external_id":"2","n":"01"}`}},
		"int as text": {intTbl, []string{`{"external_id":"1","n":"1"}`, `{"external_id":"2","n":"1 "}`}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := l.upsert(ex, alice, tc.tbl, tc.recs...)
			if e := answer(t, err); e.Status != http.StatusBadRequest || e.Code != CodeDuplicateKey {
				t.Fatalf("answer = %+v, want 400 duplicate_key", e)
			}
		})
	}
	t.Run("invalid key names its index", func(t *testing.T) {
		_, err := l.upsert(ex, alice, intTbl, `{"external_id":"1","n":1}`, `{"external_id":"2","n":"x"}`)
		e := answer(t, err)
		if e.Status != http.StatusBadRequest || e.Code != CodeInvalidInput || !strings.Contains(e.Message, "records[1]") {
			t.Fatalf("answer = %+v, want 400 invalid_input naming records[1]", e)
		}
	})
	t.Run("the first record is written under its canonical key", func(t *testing.T) {
		res := l.mustUpsert(ex, alice, uuidTbl, `{"external_id":"u","ref":"ABCDEF00-0000-0000-0000-0000000000AA"}`)
		if res[0].Key != "abcdef00-0000-0000-0000-0000000000aa" {
			t.Errorf("key = %s, want the lower case form Postgres prints", res[0].Key)
		}
		again := l.mustUpsert(ex, alice, uuidTbl, `{"external_id":"u2","ref":"abcdef00-0000-0000-0000-0000000000aa","title":"t"}`)
		if again[0].Outcome != OutcomeUpdated {
			t.Errorf("the same uuid in another case was %s, want updated", again[0].Outcome)
		}
	})
}

// T12: the classification is checked under lock. A key another session inserts after it was classified
// as new, and one it deletes after it was classified as existing, are both 409 changed with nothing
// written. The other session acts from a before hook, which runs between the two.
func TestLiveT12ClassificationChangesUnderLock(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	l.mustUpsert(l.executor(l.pool(2)), alice, tbl, `{"external_id":"present","title":"p"}`)
	q := tbl.Schema + "." + tbl.Name

	for name, tc := range map[string]struct {
		race   string
		recs   []string
		key    string
		remain string
	}{
		"inserted before the lock": {
			race: fmt.Sprintf(`insert into %s (external_id, owner) values ('late', '%s')`, q, alice),
			recs: []string{`{"external_id":"late","title":"x"}`}, key: "late", remain: "external_id = 'late' and title is null",
		},
		"deleted before the lock": {
			race: fmt.Sprintf(`delete from %s where external_id = 'present'`, q),
			recs: []string{`{"external_id":"present","title":"x"}`}, key: "present", remain: "external_id = 'absent'",
		},
	} {
		t.Run(name, func(t *testing.T) {
			// The hook runs once per call, between classify and the transaction.
			g := newHookRig(t, beforeOn(tbl.Name, 0), nil, nil, func(http.ResponseWriter, string, []byte) { l.exec(tc.race) })
			ex := New(Config{Pool: l.pool(2)}, WithHooks(g.runner, nil))
			_, err := l.upsert(ex, alice, tbl, tc.recs...)
			e := answer(t, err)
			if e.Status != http.StatusConflict || e.Code != CodeChanged || e.Key != tc.key {
				t.Fatalf("answer = %+v, want 409 changed for %s", e, tc.key)
			}
			if tc.key == "late" && l.count(tbl, "title = 'x'") != "0" {
				t.Errorf("the record was written")
			}
		})
	}
}

// T15, live half: a cancel that arrives before COMMIT leaves the table unchanged.
func TestLiveT15ACancelBeforeCommitRollsBack(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	ex := l.executor(l.pool(2))
	cols := map[string]string{"external_id": "text", "title": "text"}
	tbl.Columns = cols
	ctx, cancel := context.WithCancel(context.Background())
	plan := Plan{
		Steps: []Step{{Table: tbl, Op: OpInsert, Rows: []Row{{Index: 0, Key: "x", Fields: map[string]json.RawMessage{"external_id": json.RawMessage(`"x"`), "title": json.RawMessage(`"t"`)}}}}},
		Guard: func(context.Context, pgx.Tx) error { cancel(); return nil },
	}
	if _, err := ex.Run(ctx, l.identity(alice), plan); err == nil {
		t.Fatal("want the cancelled call to fail")
	}
	if got := l.count(tbl, "true"); got != "0" {
		t.Errorf("rows = %s, want none: the cancel came before COMMIT", got)
	}
}

// T17: 64 concurrent bulk calls over a pool of 4 do not hang: those that cannot get a connection within
// the acquire timeout answer 503 busy with Retry-After 1, the rest succeed, and the admin pool that
// Studio uses is untouched.
func TestLiveT17ConcurrentCallsOverASmallPool(t *testing.T) {
	l := newLive(t)
	tbl := l.task(`create function %s_slow() returns trigger language plpgsql as $$ begin perform pg_sleep(0.25); return new; end $$`,
		`create trigger slow before insert on %s for each row execute function %s_slow()`)
	ex := l.executor(l.pool(4), func(c *Config) { c.AcquireTimeout = 500 * time.Millisecond })
	studio := l.admin

	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, busy, other := 0, 0, 0
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// One user holds one connection (M5), so each call is its own user and it is the pool that runs out.
			_, err := l.upsert(ex, fmt.Sprintf("00000000-0000-0000-0000-%012d", i), tbl, fmt.Sprintf(`{"external_id":"k%d","title":"t"}`, i))
			mu.Lock()
			defer mu.Unlock()
			switch e, isErr := err.(*Error); {
			case err == nil:
				ok++
			case isErr && e.Code == CodeBusy && e.Status == http.StatusServiceUnavailable && e.RetryAfter == 1:
				busy++
			default:
				other++
				t.Errorf("unexpected answer: %v", err)
			}
		}()
	}
	start := time.Now()
	var studioErr error
	var one int
	studioErr = studio.QueryRow(context.Background(), `select 1`).Scan(&one)
	studioTook := time.Since(start)
	wg.Wait()
	if studioErr != nil || studioTook > 3*time.Second {
		t.Errorf("a query on the admin pool took %s (err %v) while the data pool was saturated, want under 3s", studioTook, studioErr)
	}
	if busy == 0 || ok == 0 || other != 0 {
		t.Errorf("ok=%d busy=%d other=%d, want some of each and nothing else", ok, busy, other)
	}
	if got := l.count(tbl, "true"); got != fmt.Sprint(ok) {
		t.Errorf("rows = %s, want one per successful call (%d)", got, ok)
	}
}

// T16, end to end: before hooks that wrote an audit row for records 0 to 2 stay written when the hook
// refuses record 3, and the table is unchanged. The audit rows are the documented cost of running hooks
// before the transaction.
func TestLiveT16AuditRowsOfEarlierHooksStayWhenALaterOneRefuses(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	l.exec(fmt.Sprintf(`create table %s.audit (n serial primary key, note text)`, l.schema))
	setup := l.executor(l.pool(2))
	var seed []string
	for i := 0; i < 5; i++ {
		seed = append(seed, fmt.Sprintf(`{"external_id":"r%d","title":"old"}`, i))
	}
	l.mustUpsert(setup, alice, tbl, seed...)

	var g *hookRig
	g = newHookRig(t, beforeOn(tbl.Name, 0), nil, nil, func(w http.ResponseWriter, event string, _ []byte) {
		n := g.count(event)
		if n == 4 {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"why":"no"}`))
			return
		}
		l.exec(fmt.Sprintf(`insert into %s.audit (note) values ('hook %d')`, l.schema, n))
	})
	ex := New(Config{Pool: l.pool(2), Budget: Budget{HookConcurrency: 1}}, WithHooks(g.runner, nil))
	var recs []string
	for i := 0; i < 5; i++ {
		recs = append(recs, fmt.Sprintf(`{"external_id":"r%d","title":"new"}`, i))
	}
	_, err := l.upsert(ex, alice, tbl, recs...)
	if e := answer(t, err); e.Status != http.StatusConflict || e.Code != CodeRefused || e.Key != "r3" {
		t.Fatalf("answer = %+v, want the hook's 409 for r3", e)
	}
	if got := l.count(tbl, "title = 'new'"); got != "0" {
		t.Errorf("the table changed")
	}
	if got := l.scalar(fmt.Sprintf(`select count(*) from %s.audit`, l.schema)); got != "3" {
		t.Errorf("audit rows = %s, want the 3 hooks that ran before the refusal", got)
	}
}

// Hooks see the rows the REST path would show them, and what they return replaces the rows.
func TestLiveHooksSeeAndReplaceTheRows(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	l.mustUpsert(l.executor(l.pool(2)), alice, tbl, `{"external_id":"old","title":"o"}`)
	g := newHookRig(t, beforeOn(tbl.Name, 0), nil, nil, func(w http.ResponseWriter, _ string, body []byte) {
		if strings.Contains(string(body), `"rows"`) {
			_, _ = w.Write([]byte(`{"rows":[{"external_id":"n1","title":"from hook"},{"external_id":"n2","title":"also"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"patch":{"title":"patched"}}`))
	})
	ex := New(Config{Pool: l.pool(2)}, WithHooks(g.runner, nil))
	res := l.mustUpsert(ex, alice, tbl, `{"external_id":"n1","title":"mine"}`, `{"external_id":"n2"}`, `{"external_id":"old","title":"changed"}`)

	if field(t, res[0].Record, "title") != "from hook" || field(t, res[1].Record, "title") != "also" || field(t, res[2].Record, "title") != "patched" {
		t.Fatalf("records = %s %s %s, want the hooks' rows and patch", res[0].Record, res[1].Record, res[2].Record)
	}
	inserts, updates := g.bodies(modelhooks.EventBeforeChange)[0], g.bodies(modelhooks.EventBeforeChange)[1]
	if !strings.Contains(inserts, `"operation":"insert"`) || strings.Count(inserts, "external_id") != 2 {
		t.Errorf("the insert hook was called with %s, want one call with both new rows", inserts)
	}
	if !strings.Contains(updates, `"operation":"update"`) || !strings.Contains(updates, `external_id=eq.old`) || strings.Contains(updates, `"external_id":"old"`) {
		t.Errorf("the update hook was called with %s, want a patch without the key and a key filter", updates)
	}
}

// After hooks fire from here, once, with the rows read back, after COMMIT.
func TestLiveAfterHooksFireOnceAfterCommit(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	g := newHookRig(t, afterOn(tbl.Name), nil, nil, nil)
	ex := New(Config{Pool: l.pool(2)}, WithHooks(g.runner, nil))
	l.mustUpsert(ex, alice, tbl, `{"external_id":"a","title":"A"}`, `{"external_id":"b","title":"B"}`)
	l.mustUpsert(ex, alice, tbl, `{"external_id":"a","title":"A2"}`)
	if err := ex.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := g.bodies(modelhooks.EventAfterChange)
	if len(calls) != 2 {
		t.Fatalf("%d after hook calls, want one for the insert step and one for the update: %v", len(calls), calls)
	}
	if !strings.Contains(calls[0], `"operation":"insert"`) || !strings.Contains(calls[1], `"operation":"update"`) {
		t.Errorf("after hooks = %v", calls)
	}
}

// T11: a step that takes a value from an earlier one runs its hook inside the transaction, and a hook
// that writes the parent row the transaction holds locked cannot hang the call: it answers 503 within
// the budget and rolls back.
func TestLiveT11AHookInsideTheTransactionCannotHangOnItsOwnLock(t *testing.T) {
	l := newLive(t)
	parent := l.task()
	l.exec(fmt.Sprintf(`create table %s.child (id serial primary key, parent_id uuid not null, note text)`, l.schema),
		fmt.Sprintf(`grant select, insert, update on %s.child to authenticated`, l.schema),
		fmt.Sprintf(`grant usage on sequence %s.child_id_seq to authenticated`, l.schema))
	child := Table{Schema: l.schema, Name: "child", Key: []string{"id"},
		Columns:   map[string]string{"id": "integer", "parent_id": "uuid", "note": "text"},
		Returning: []string{"id", "parent_id", "note"}}
	parent.Columns = map[string]string{"id": "uuid", "external_id": "text", "title": "text"}
	l.mustUpsert(l.executor(l.pool(2)), alice, Table{Schema: parent.Schema, Name: parent.Name, Key: parent.Key, UpsertKey: "external_id",
		Returning: parent.Returning}, `{"external_id":"p","title":"first"}`)
	pq := parent.Schema + "." + parent.Name

	g := newHookRig(t, map[string]modelhooks.TableHooksView{"child": {modelhooks.EventBeforeChange: {Function: "c", TimeoutMs: 3000}}}, nil, nil,
		func(w http.ResponseWriter, _ string, _ []byte) {
			// The hook writes the parent through "REST": another session, which must wait for our lock.
			conn, err := pgx.Connect(context.Background(), l.adminDS)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			defer func() { _ = conn.Close(context.Background()) }()
			if _, err = conn.Exec(context.Background(), `set lock_timeout = '1s'`); err == nil {
				_, err = conn.Exec(context.Background(), fmt.Sprintf(`update %s set title = 'hook was here' where external_id = 'p'`, pq))
			}
			if err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})
	ex := New(Config{Pool: l.pool(2), Budget: Budget{Total: 8 * time.Second}}, WithHooks(g.runner, nil))
	plan := Plan{Steps: []Step{
		{Table: parent, Op: OpUpdate, Rows: []Row{{Index: 0, Key: "p", Fields: map[string]json.RawMessage{"title": json.RawMessage(`"second"`)}, Match: map[string]string{"external_id": "p"}}}},
		{Table: child, Op: OpInsert, Rows: []Row{{Index: 0, Key: "c", Fields: map[string]json.RawMessage{"note": json.RawMessage(`"n"`)}, From: map[string]Ref{"parent_id": {Step: 0, Row: 0, Column: "id"}}}}},
	}}
	start := time.Now()
	_, err := ex.Run(context.Background(), l.identity(alice), plan)
	e := answer(t, err)
	if e.Status != http.StatusServiceUnavailable {
		t.Fatalf("answer = %+v, want 503", e)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %s: the hook's wait on our lock must be bounded", took)
	}
	if got := l.scalar(fmt.Sprintf(`select title from %s where external_id = 'p'`, pq)); got != "first" {
		t.Errorf("title = %s, want the transaction rolled back", got)
	}
}

// A later step takes the id an earlier step wrote, with no hooks involved: the parent and its child land
// together, and a failure in the child rolls the parent back.
func TestLiveAStepCanTakeAValueFromAnEarlierOne(t *testing.T) {
	l := newLive(t)
	parent := l.task()
	l.exec(fmt.Sprintf(`create table %s.child (id serial primary key, parent_id uuid not null references %s.%s(id), note text not null)`, l.schema, parent.Schema, parent.Name),
		fmt.Sprintf(`grant select, insert, update on %s.child to authenticated`, l.schema),
		fmt.Sprintf(`grant usage on sequence %s.child_id_seq to authenticated`, l.schema))
	parent.Columns = map[string]string{"id": "uuid", "external_id": "text", "title": "text"}
	child := Table{Schema: l.schema, Name: "child", Key: []string{"id"},
		Columns:   map[string]string{"id": "integer", "parent_id": "uuid", "note": "text"},
		Returning: []string{"id", "parent_id", "note"}}
	ex := l.executor(l.pool(2))
	step := func(note string) Plan {
		fields := map[string]json.RawMessage{}
		if note != "" {
			fields["note"] = json.RawMessage(`"` + note + `"`)
		}
		return Plan{Steps: []Step{
			{Table: parent, Op: OpInsert, Rows: []Row{{Index: 0, Key: "p", Fields: map[string]json.RawMessage{"external_id": json.RawMessage(`"p"`)}}}},
			{Table: child, Op: OpInsert, Rows: []Row{{Index: 0, Key: "c", Fields: fields, From: map[string]Ref{"parent_id": {Step: 0, Row: 0, Column: "id"}}}}},
		}}
	}
	if _, err := ex.Run(context.Background(), l.identity(alice), step("")); err == nil {
		t.Fatal("want the child without a note to fail")
	}
	if got := l.count(parent, "true"); got != "0" {
		t.Fatalf("parent rows = %s, want the failed child to roll the parent back", got)
	}
	written, err := ex.Run(context.Background(), l.identity(alice), step("ok"))
	if err != nil {
		t.Fatal(err)
	}
	pid, cpid := field(t, written[0].Record, "id"), field(t, written[1].Record, "parent_id")
	if len(written) != 2 || pid != cpid || pid == "" {
		t.Fatalf("written = %v, want the child's parent_id to be the parent's id", written)
	}
}

// Masks hold on what a bulk write returns: a field the caller may not read comes back null in the
// record, though the write stored it.
func TestLiveMasksHoldOnTheRecordsAWriteReturns(t *testing.T) {
	l := newLive(t)
	tbl := l.task(`create extension if not exists supatype_mask`, `alter table %s add column note text`)
	q := tbl.Schema + "." + tbl.Name
	l.exec(fmt.Sprintf(`create function %s.can_read_note(t %s) returns boolean language sql stable as $$ select $1.status <> 'private' $$`, l.schema, q),
		fmt.Sprintf(`security label for supatype on column %s.note is 'MASK READ %s.can_read_note'`, q, l.schema))
	tbl.Returning = append(tbl.Returning, "note")
	l.exec(fmt.Sprintf(`insert into %s (external_id, owner, status, note) values ('open', '%s', 'open', 'visible'), ('hidden', '%s', 'private', 'secret')`, q, alice, alice))
	ex := l.executor(l.pool(1))
	res := l.mustUpsert(ex, alice, tbl, `{"external_id":"open","title":"t1"}`, `{"external_id":"hidden","title":"t2"}`)
	if got := field(t, res[0].Record, "note"); got != "visible" {
		t.Errorf("note of the open record = %q", got)
	}
	if got := field(t, res[1].Record, "note"); got != "null" {
		t.Errorf("note of the private record = %q, want it masked", got)
	}
	if got := l.scalar(fmt.Sprintf(`select note from %s where external_id = 'hidden'`, q)); got != "secret" {
		t.Errorf("stored note = %q, want it untouched", got)
	}
}

// A statement that outlives Budget.Statement ends the call with 504 and rolls everything back.
func TestLiveAStatementTimeoutRollsBack(t *testing.T) {
	l := newLive(t)
	tbl := l.task(`create function %s_slow() returns trigger language plpgsql as $$ begin if new.external_id = 'slow' then perform pg_sleep(2); end if; return new; end $$`,
		`create trigger slow before insert on %s for each row execute function %s_slow()`)
	ex := l.executor(l.pool(2), func(c *Config) { c.Budget.Statement = 300 * time.Millisecond })
	_, err := l.upsert(ex, alice, tbl, `{"external_id":"fast"}`, `{"external_id":"slow"}`)
	if e := answer(t, err); e.Status != http.StatusGatewayTimeout || e.Code != CodeTimeout {
		t.Fatalf("answer = %+v, want 504 timeout", e)
	}
	if got := l.count(tbl, "true"); got != "0" {
		t.Errorf("rows = %s, want the fast record rolled back too", got)
	}
}

// A connection that carried a failed call is clean for the next: no role, no claims (T19 for writes).
func TestLiveAFailedWriteLeavesNothingOnTheConnection(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	pool := l.pool(1)
	ex := l.executor(pool)
	if _, err := l.upsert(ex, alice, tbl, `{"external_id":"a","status":null}`); err == nil {
		t.Fatal("want the null status to fail")
	}
	conn, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var user, session, claims string
	if err := conn.QueryRow(context.Background(), `select current_user, session_user, coalesce(current_setting('request.jwt.claims', true), '')`).Scan(&user, &session, &claims); err != nil {
		t.Fatal(err)
	}
	if user != session || claims != "" {
		t.Errorf("current_user=%s session_user=%s claims=%q, want a clean connection", user, session, claims)
	}
	if n := pool.Stat().NewConnsCount(); n != 1 {
		t.Errorf("the pool opened %d connections, want the one to be reused", n)
	}
}

// A record that names only its key has nothing to change: it is reported as updated with the row as it
// is, and no hook is asked to judge an empty patch.
func TestLiveAnUpdateThatNamesOnlyTheKeyChangesNothing(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	g := newHookRig(t, beforeOn(tbl.Name, 0), nil, nil, nil)
	ex := New(Config{Pool: l.pool(2)}, WithHooks(g.runner, nil))
	l.mustUpsert(ex, alice, tbl, `{"external_id":"a","title":"kept"}`)
	before := g.count(modelhooks.EventBeforeChange)

	res := l.mustUpsert(ex, alice, tbl, `{"external_id":"a"}`)
	if res[0].Outcome != OutcomeUpdated || field(t, res[0].Record, "title") != "kept" {
		t.Fatalf("result = %+v, want updated with the row as it is", res[0])
	}
	if n := g.count(modelhooks.EventBeforeChange); n != before {
		t.Errorf("a hook was called for an empty patch")
	}
}

// A cancel that arrives after the last statement and before COMMIT is sent still rolls back: Commit
// looks at the caller's context first, and only then detaches itself from it.
func TestLiveACancelBetweenTheLastStatementAndCommitRollsBack(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	ex := l.executor(l.pool(1))
	ctx, cancel := context.WithCancel(context.Background())
	tx, err := ex.Begin(ctx, l.identity(alice), BeginOptions{Method: http.MethodPost, Path: tbl.path()})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Close()
	if _, err := tx.Pgx().Exec(ctx, fmt.Sprintf(`insert into %s.%s (external_id) values ('x')`, tbl.Schema, tbl.Name)); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := tx.Commit(ctx); err == nil {
		t.Fatal("Commit succeeded after the caller cancelled")
	}
	tx.Close()
	if got := l.count(tbl, "true"); got != "0" {
		t.Errorf("rows = %s, want the cancelled call rolled back", got)
	}
}
