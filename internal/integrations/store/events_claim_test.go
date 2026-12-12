package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type call struct {
	sql  string
	args []any
}

// fakeQuerier records statements and answers from canned values.
type fakeQuerier struct {
	calls    []call
	rows     [][]any
	scanErr  error
	rowsErr  error
	queryErr error
	// affected is the rows each Exec reports, in order; the last repeats.
	affected []int64
	execErr  error
	got      bool
}

func (f *fakeQuerier) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	f.calls = append(f.calls, call{sql, args})
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	return &fakeRows{q: f, at: -1}, nil
}

func (f *fakeQuerier) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.calls = append(f.calls, call{sql, args})
	if f.execErr != nil {
		return pgconn.CommandTag{}, f.execErr
	}
	n := int64(0)
	if len(f.affected) > 0 {
		n = f.affected[0]
		if len(f.affected) > 1 {
			f.affected = f.affected[1:]
		}
	}
	return pgconn.NewCommandTag(fmt.Sprintf("UPDATE %d", n)), nil
}

func (f *fakeQuerier) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	f.calls = append(f.calls, call{sql, args})
	return fakeRow{q: f}
}

type fakeRow struct{ q *fakeQuerier }

func (r fakeRow) Scan(dest ...any) error {
	if r.q.scanErr != nil {
		return r.q.scanErr
	}
	*(dest[0].(*bool)) = r.q.got
	return nil
}

type fakeRows struct {
	pgx.Rows
	q  *fakeQuerier
	at int
}

func (r *fakeRows) Next() bool { r.at++; return r.at < len(r.q.rows) }
func (r *fakeRows) Close()     {}
func (r *fakeRows) Err() error { return r.q.rowsErr }
func (r *fakeRows) Scan(dest ...any) error {
	if r.q.scanErr != nil {
		return r.q.scanErr
	}
	row := r.q.rows[r.at]
	*(dest[0].(*int64)) = row[0].(int64)
	*(dest[1].(*string)) = row[1].(string)
	*(dest[2].(*string)) = row[2].(string)
	*(dest[3].(*string)) = row[3].(string)
	*(dest[4].(*string)) = row[4].(string)
	*(dest[5].(*map[string]string)) = row[5].(map[string]string)
	*(dest[6].(*json.RawMessage)) = row[6].(json.RawMessage)
	*(dest[7].(*int)) = row[7].(int)
	return nil
}

func TestClaimTakesDueRowsWithSkipLocked(t *testing.T) {
	q := &fakeQuerier{rows: [][]any{
		{int64(1), "acme", "e1", "orders/save", "t1", map[string]string{"x": "y"}, json.RawMessage(`{"a":1}`), 1},
		{int64(2), "acme", "e2", "orders/save", "t1", map[string]string{}, json.RawMessage(`{}`), 3},
	}}
	got, err := claimEvents(context.Background(), q, 50, 5*time.Minute)
	if err != nil || len(got) != 2 {
		t.Fatalf("claim = %v, %v", got, err)
	}
	if got[0].EventID != "e1" || got[0].Headers["x"] != "y" || string(got[0].Body) != `{"a":1}` || got[1].Attempts != 3 {
		t.Errorf("rows = %+v", got)
	}
	sql := strings.ToLower(q.calls[0].sql)
	for _, want := range []string{"for update skip locked", "limit $1", "state = 'processing'", "attempts + 1", "make_interval(secs => $2)", "returning"} {
		if !strings.Contains(sql, want) {
			t.Errorf("claim SQL lacks %q", want)
		}
	}
	if q.calls[0].args[0] != 50 || q.calls[0].args[1] != 300.0 {
		t.Errorf("args = %v", q.calls[0].args)
	}
}

func TestClaimFailures(t *testing.T) {
	for name, q := range map[string]*fakeQuerier{
		"query": {queryErr: errors.New("down")},
		"scan":  {rows: [][]any{{}}, scanErr: errors.New("bad row")},
		"rows":  {rowsErr: errors.New("cut off")},
	} {
		if _, err := claimEvents(context.Background(), q, 1, time.Second); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestSettlingAnEventOnlyTouchesAClaimedRow(t *testing.T) {
	for _, sql := range []string{completeEventSQL, retryEventSQL, killEventSQL} {
		if !strings.Contains(sql, "state = 'processing'") {
			t.Errorf("a settle must be guarded by the claim: %s", sql)
		}
	}
	q := &fakeQuerier{}
	if err := writeEvent(context.Background(), q, killEventSQL, int64(4), "why"); err != nil || q.calls[0].args[1] != "why" {
		t.Errorf("writeEvent = %v %v", err, q.calls)
	}
	q.execErr = errors.New("down")
	if err := writeEvent(context.Background(), q, killEventSQL, int64(4), "why"); err == nil {
		t.Error("want an error")
	}
}

func TestReplayPicksByIDOrByIntegrationAndState(t *testing.T) {
	q := &fakeQuerier{affected: []int64{2}}
	n, err := replayEvents(context.Background(), q, ReplayFilter{IDs: []int64{1, 2}})
	if err != nil || n != 2 {
		t.Fatalf("replay = %d, %v", n, err)
	}
	if !strings.Contains(q.calls[0].sql, "attempts = 0") || !strings.Contains(q.calls[0].sql, "id = any($1)") ||
		!strings.Contains(q.calls[0].sql, "state in ('failed', 'dead', 'done')") {
		t.Errorf("sql = %s", q.calls[0].sql)
	}
	if _, err := replayEvents(context.Background(), q, ReplayFilter{Integration: "acme", State: EventDead}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(q.calls[1].sql, "integration = $1 and state = $2") || q.calls[1].args[1] != EventDead {
		t.Errorf("second call = %+v", q.calls[1])
	}
	q.execErr = errors.New("down")
	if _, err := replayEvents(context.Background(), q, ReplayFilter{IDs: []int64{1}}); err == nil {
		t.Error("want an error")
	}
}

func TestPurgeDeletesInBatchesUntilOneComesBackShort(t *testing.T) {
	q := &fakeQuerier{affected: []int64{5, 5, 2}}
	done, dead := time.Unix(100, 0), time.Unix(50, 0)
	n, err := purgeEvents(context.Background(), q, done, dead, 5)
	if err != nil || n != 12 || len(q.calls) != 3 {
		t.Fatalf("purge = %d, %v, calls %d", n, err, len(q.calls))
	}
	if q.calls[0].args[0] != done || q.calls[0].args[1] != dead || q.calls[0].args[2] != 5 {
		t.Errorf("args = %v", q.calls[0].args)
	}
	if !strings.Contains(q.calls[0].sql, "state = 'done'") || !strings.Contains(q.calls[0].sql, "state = 'dead'") ||
		strings.Contains(q.calls[0].sql, "'failed'") {
		t.Errorf("only done and dead rows may go: %s", q.calls[0].sql)
	}
	q.execErr = errors.New("down")
	if _, err := purgeEvents(context.Background(), q, done, dead, 5); err == nil {
		t.Error("want an error")
	}
}

func TestTheLeaderLockIsHeldForTheWorkAndReleased(t *testing.T) {
	q := &fakeQuerier{got: true}
	ran := false
	led, err := withLock(context.Background(), q, func(context.Context) error { ran = true; return nil })
	if err != nil || !led || !ran {
		t.Fatalf("withLock = %v %v ran=%v", led, err, ran)
	}
	if len(q.calls) != 2 || !strings.Contains(q.calls[0].sql, "pg_try_advisory_lock") || !strings.Contains(q.calls[1].sql, "pg_advisory_unlock") {
		t.Errorf("calls = %+v", q.calls)
	}
}

func TestAReplicaThatDoesNotGetTheLockDoesNothing(t *testing.T) {
	q := &fakeQuerier{got: false}
	led, err := withLock(context.Background(), q, func(context.Context) error { t.Error("ran without the lock"); return nil })
	if err != nil || led || len(q.calls) != 1 {
		t.Errorf("withLock = %v %v calls %d", led, err, len(q.calls))
	}
}

func TestTheLockIsReleasedEvenWhenTheWorkFailsOrTheContextEnds(t *testing.T) {
	q := &fakeQuerier{got: true}
	ctx, cancel := context.WithCancel(context.Background())
	boom := errors.New("boom")
	led, err := withLock(ctx, q, func(context.Context) error { cancel(); return boom })
	if !led || !errors.Is(err, boom) || len(q.calls) != 2 {
		t.Errorf("withLock = %v %v calls %d", led, err, len(q.calls))
	}
	q = &fakeQuerier{got: true, execErr: errors.New("gone")}
	if _, err := withLock(context.Background(), q, func(context.Context) error { return nil }); err == nil {
		t.Error("a failed release must be reported")
	}
	q = &fakeQuerier{scanErr: errors.New("down")}
	if led, err := withLock(context.Background(), q, nil); led || err == nil {
		t.Errorf("a failed lock query: %v %v", led, err)
	}
}
