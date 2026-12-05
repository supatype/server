package txwrite

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// Claims that cannot be encoded end a Begin before it sends anything, and give the user's slot back.
func TestLiveBeginRefusesClaimsThatCannotBeEncoded(t *testing.T) {
	l := newLive(t)
	ex := l.executor(l.pool(1))
	bad := l.identity(alice)
	bad.Claims = map[string]any{"role": AppRole, "sub": alice, "bad": make(chan int)}
	if _, err := ex.Begin(context.Background(), bad, BeginOptions{}); err == nil {
		t.Fatal("Begin accepted claims that cannot be encoded")
	}
	tx, err := l.begin(ex, true)
	if err != nil {
		t.Fatalf("the next call: %v", err)
	}
	tx.Close()
}

// An update of a row the caller cannot update matches nothing, which is an answer and not a silent no-op:
// 404 when the caller cannot read the row either, 403 when it can. A field value that is not JSON is the caller's error, not a write.
func TestLiveRunRefusesWhatTheCallerMayNotChangeAndWhatCannotBeEncoded(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	tbl.Columns = map[string]string{"id": "uuid", "external_id": "text", "title": "text"}
	l.exec(fmt.Sprintf(`insert into %s.%s (external_id, owner) values ('theirs', '%s')`, tbl.Schema, tbl.Name, bob))
	ex := l.executor(l.pool(1))

	update := Plan{Steps: []Step{{Table: tbl, Op: OpUpdate, Rows: []Row{{Key: "theirs", Fields: map[string]json.RawMessage{"title": json.RawMessage(`"x"`)}, Match: map[string]string{"external_id": "theirs"}}}}}}
	_, err := ex.Run(context.Background(), l.identity(alice), update)
	if e := answer(t, err); e.Status != http.StatusNotFound || e.Code != CodeNotFound {
		t.Errorf("got %+v, want 404 not_found for a row the caller cannot read", e)
	}
	l.exec(fmt.Sprintf(`create policy everyone_reads on %s.%s for select using (true)`, tbl.Schema, tbl.Name))
	_, err = ex.Run(context.Background(), l.identity(alice), update)
	if e := answer(t, err); e.Status != http.StatusForbidden || e.Code != CodeForbidden {
		t.Errorf("got %+v, want 403 forbidden for a row the caller can read but not change", e)
	}

	broken := Plan{Steps: []Step{{Table: tbl, Op: OpInsert, Rows: []Row{{Key: "k", Fields: map[string]json.RawMessage{"title": json.RawMessage(`{`)}}}}}}
	if _, err := ex.Run(context.Background(), l.identity(alice), broken); err == nil {
		t.Error("a field that is not JSON was written")
	}
}

// A step made only of its references (no fields of its own) takes its values from the step before it.
func TestLiveAStepMadeOnlyOfReferencesIsWritten(t *testing.T) {
	l := newLive(t)
	parent := l.task()
	parent.Columns = map[string]string{"id": "uuid", "external_id": "text"}
	l.exec(fmt.Sprintf(`create table %s.link (id serial primary key, parent_id uuid not null references %s.%s(id))`, l.schema, parent.Schema, parent.Name),
		fmt.Sprintf(`grant select, insert on %s.link to authenticated`, l.schema),
		fmt.Sprintf(`grant usage on sequence %s.link_id_seq to authenticated`, l.schema))
	link := Table{Schema: l.schema, Name: "link", Key: []string{"id"}, Columns: map[string]string{"id": "integer", "parent_id": "uuid"}, Returning: []string{"id", "parent_id"}}
	plan := Plan{Steps: []Step{
		{Table: parent, Op: OpInsert, Rows: []Row{{Key: "p", Fields: map[string]json.RawMessage{"external_id": json.RawMessage(`"p"`)}}}},
		{Table: link, Op: OpInsert, Rows: []Row{{Key: "l", From: map[string]Ref{"parent_id": {Step: 0, Row: 0, Column: "id"}}}}},
	}}
	if _, err := l.executor(l.pool(1)).Run(context.Background(), l.identity(alice), plan); err != nil {
		t.Fatal(err)
	}
}

// The upsert key must be a column of the table.
func TestLiveUpsertRefusesAKeyThatIsNotAColumn(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	tbl.UpsertKey = "nope"
	tbl.Columns = map[string]string{"id": "uuid", "external_id": "text"}
	_, err := l.upsert(l.executor(l.pool(1)), alice, tbl, `{"nope":"x"}`)
	if e := answer(t, err); e.Code != CodeInvalidInput {
		t.Errorf("got %+v, want invalid_input", e)
	}
}

// keyError finds the key the database refused. When no key is at fault, or a savepoint cannot be made, it
// gives back the batch's own error.
func TestLiveKeyErrorFallsBackToTheBatchError(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	tbl.Columns = map[string]string{"id": "uuid", "external_id": "text"}
	batch := &pgconn.PgError{Code: "22P02", Message: "batch"}

	tx, err := l.begin(l.executor(l.pool(1)), true)
	if err != nil {
		t.Fatal(err)
	}
	if got := keyError(context.Background(), tx.Pgx(), tbl, nil, batch); got != error(batch) {
		t.Errorf("no key at fault: got %v", got)
	}
	if got := keyError(context.Background(), tx.Pgx(), tbl, []string{"fine"}, batch); got != error(batch) {
		t.Errorf("every key fine on its own: got %v", got)
	}
	tx.Close()

	tr := &breakOn{match: func(s string) bool { return strings.HasPrefix(s, "savepoint") }}
	ex := l.executor(faultPool(t, l, l.dataDSN, tr, true))
	tx, err = l.begin(ex, true)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Close()
	tr.armed.Store(true)
	if got := keyError(context.Background(), tx.Pgx(), tbl, []string{"a"}, batch); got != error(batch) {
		t.Errorf("a savepoint that cannot be made: got %v", got)
	}
}

// A row the caller may read but not update is 403, and when the read that tells it apart from a row another
// session removed fails, the call fails and leaves the row alone.
func TestLiveAMissedLockIsExplainedAndTheExplanationCanFail(t *testing.T) {
	l := newLive(t)
	tbl := l.task(`create policy see_all on %s for select using (true)`)
	l.exec(fmt.Sprintf(`insert into %s.%s (external_id, owner, title) values ('theirs', '%s', 'before')`, tbl.Schema, tbl.Name, bob))
	classify := func(s string) bool {
		return strings.Contains(s, "= any($1::text[]::") && !strings.HasSuffix(s, "for update")
	}

	_, err := l.upsert(l.executor(l.pool(1)), alice, tbl, `{"external_id":"theirs","title":"after"}`)
	if e := answer(t, err); e.Status != http.StatusForbidden {
		t.Fatalf("got %+v, want 403", e)
	}

	tr := &breakOn{match: classify}
	tr.skip.Store(1) // the classification passes, the second read (the explanation) is the one that fails
	ex := l.executor(faultPool(t, l, l.dataDSN, tr, true))
	tr.armed.Store(true)
	if _, err := l.upsert(ex, alice, tbl, `{"external_id":"theirs","title":"after"}`); err == nil || tr.hits.Load() == 0 {
		t.Fatalf("err = %v after %d hits, want the failure of the explanation", err, tr.hits.Load())
	}
	if got := l.scalar(fmt.Sprintf(`select title from %s.%s where external_id = 'theirs'`, tbl.Schema, tbl.Name)); got != "before" {
		t.Errorf("title = %s", got)
	}
}
