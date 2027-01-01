package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// textRows answers a query whose single column is text.
type textRows struct {
	pgx.Rows
	q  *syncQuerier
	at int
}

func (r *textRows) Next() bool { r.at++; return r.at < len(r.q.rows) }
func (r *textRows) Close()     {}
func (r *textRows) Err() error { return r.q.rowsErr }
func (r *textRows) Scan(dest ...any) error {
	if r.q.scanErr != nil {
		return r.q.scanErr
	}
	*(dest[0].(*string)) = r.q.rows[r.at][0].(string)
	return nil
}

// textQuerier is a syncQuerier whose queries return text rows.
type textQuerier struct{ *syncQuerier }

func (q textQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if _, err := q.syncQuerier.Query(ctx, sql, args...); err != nil {
		return nil, err
	}
	return &textRows{q: q.syncQuerier, at: -1}, nil
}

func TestTheFirstCopyAndThePeriodicClaimShareOneStatement(t *testing.T) {
	first, periodic := strings.ToLower(claimSyncSQL), strings.ToLower(claimPhasesSQL)
	if strings.Contains(first, "{phase}") || strings.Contains(periodic, "{phase}") {
		t.Fatal("the phase filter was not filled in")
	}
	if !strings.Contains(first, "s.phase = 'first_copy'") || !strings.Contains(periodic, "s.phase = any($3::text[])") {
		t.Error("each claim filters on its own phases")
	}
	rest := func(sql, filter string) string { return strings.Replace(sql, filter, "", 1) }
	if rest(first, "s.phase = 'first_copy'") != rest(periodic, "s.phase = any($3::text[])") {
		t.Error("the two claims must differ only in the phase filter: one tenant at a time, same lease rule")
	}
}

func TestClaimingPeriodicPhasesPassesThePhasesAndTheLease(t *testing.T) {
	s := &syncQuerier{rows: [][]any{{"acme", "t1", "orders", PhaseChanges, "2026-12-01T00:00:00Z", 0}}}
	got, err := claimRows(context.Background(), s, claimPhasesSQL, 3, (10 * time.Minute).Seconds(), PeriodicPhases)
	if err != nil || len(got) != 1 || got[0].Phase != PhaseChanges || got[0].Cursor != "2026-12-01T00:00:00Z" {
		t.Fatalf("claim = %v, %v", got, err)
	}
	if phases := s.calls[0].args[2].([]string); !slices.Equal(phases, []string{PhaseChanges, PhaseSweep, PhaseCatchUp}) {
		t.Errorf("phases = %v", phases)
	}
}

func TestSchedulingAFollowUpOnlyAddsRowsForTenantsWhoseFirstCopyIsDone(t *testing.T) {
	sql := strings.ToLower(followUpSQL)
	for _, want := range []string{"f.phase = 'first_copy' and f.status = 'idle'", "on conflict (integration, tenant, source_table, phase) do nothing",
		"$4::timestamptz", "nullif($5::text, '')"} {
		if !strings.Contains(sql, want) {
			t.Errorf("follow-up SQL lacks %q", want)
		}
	}
}

func TestEachPeriodicWriteIsGuardedByTheClaim(t *testing.T) {
	for _, sql := range []string{completePhaseSQL, touchSyncSQL} {
		if !strings.Contains(sql, "status = 'running'") {
			t.Errorf("a write must be guarded by the claim: %s", sql)
		}
	}
	if !strings.Contains(completePhaseSQL, "status = 'due', due_at = $5, cursor = nullif($6::text, '')") ||
		!strings.Contains(completePhaseSQL, "run_id = null") {
		t.Error("a finished run waits for its next turn, keeping the mark")
	}
	if !strings.Contains(startSweepSQL, "delete from integrations.sweep_seen") || !strings.Contains(startSweepSQL, "gen_random_uuid()") {
		t.Error("a new sweep run drops what an interrupted one left and gets a fresh id")
	}
}

func TestPeriodicWritesCarryTheirValues(t *testing.T) {
	q := &syncQuerier{}
	next := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	if err := writeSync(context.Background(), q, completePhaseSQL, syncKey, next, "mark"); err != nil {
		t.Fatal(err)
	}
	if q.calls[0].args[4] != next || q.calls[0].args[5] != "mark" {
		t.Errorf("args = %v", q.calls[0].args)
	}
}

func TestQueryingTextColumns(t *testing.T) {
	q := textQuerier{&syncQuerier{rows: [][]any{{"x"}, {"y"}}}}
	got, err := queryStrings(context.Background(), q, unseenSQL, "run", []string{"x", "y", "z"})
	if err != nil || len(got) != 2 || got[0] != "x" || got[1] != "y" {
		t.Fatalf("got = %v, %v", got, err)
	}
	for name, bad := range map[string]*syncQuerier{
		"query": {queryErr: errors.New("down")},
		"scan":  {rows: [][]any{{"x"}}, scanErr: errors.New("bad")},
		"rows":  {rowsErr: errors.New("cut off")},
	} {
		if _, err := queryStrings(context.Background(), textQuerier{bad}, unseenSQL, "run", nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestSeenIdsAreRecordedAndFilteredByRun(t *testing.T) {
	for _, want := range []string{"insert into integrations.sweep_seen", "on conflict do nothing"} {
		if !strings.Contains(addSeenSQL, want) {
			t.Errorf("record SQL lacks %q", want)
		}
	}
	if !strings.Contains(unseenSQL, "not exists") || !strings.Contains(unseenSQL, "s.run_id = $1::uuid") {
		t.Error("the unseen ids are those with no row for this run")
	}
	if !strings.Contains(clearSeenSQL, "where run_id = $1::uuid") {
		t.Error("clearing is by run")
	}
}
