package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// syncQuerier answers the sync_state statements: Query hands back the canned rows, Exec records.
type syncQuerier struct {
	calls    []call
	rows     [][]any
	scanErr  error
	rowsErr  error
	queryErr error
	execErr  error
}

func (q *syncQuerier) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	q.calls = append(q.calls, call{sql, args})
	if q.queryErr != nil {
		return nil, q.queryErr
	}
	return &syncRows{q: q, at: -1}, nil
}

func (q *syncQuerier) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q.calls = append(q.calls, call{sql, args})
	return pgconn.NewCommandTag("UPDATE 1"), q.execErr
}

type syncRows struct {
	pgx.Rows
	q  *syncQuerier
	at int
}

func (r *syncRows) Next() bool { r.at++; return r.at < len(r.q.rows) }
func (r *syncRows) Close()     {}
func (r *syncRows) Err() error { return r.q.rowsErr }
func (r *syncRows) Scan(dest ...any) error {
	if r.q.scanErr != nil {
		return r.q.scanErr
	}
	row := r.q.rows[r.at]
	*(dest[0].(*string)) = row[0].(string)
	*(dest[1].(*string)) = row[1].(string)
	*(dest[2].(*string)) = row[2].(string)
	*(dest[3].(*string)) = row[3].(string)
	*(dest[4].(*string)) = row[4].(string)
	*(dest[5].(*int)) = row[5].(int)
	return nil
}

var syncKey = SyncKey{Integration: "acme", Tenant: "account-1.example.test", Table: "orders", Phase: PhaseFirstCopy}

func TestTheSyncStateMigrationIsLoadedAfterConnections(t *testing.T) {
	set, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	list, err := set.Load()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range list {
		found = found || (m.Version == 4 && strings.Contains(m.Name, "sync_state"))
	}
	if !found {
		t.Errorf("0004_sync_state is not in the set: %+v", list)
	}
}

func TestEnsuringSyncStateInsertsDueRowsAndPullsAWaitingOneForward(t *testing.T) {
	q := &syncQuerier{}
	if err := ensureSync(context.Background(), q, "acme", "t1", []string{"orders", "carts"}); err != nil {
		t.Fatal(err)
	}
	sql := strings.ToLower(q.calls[0].sql)
	for _, want := range []string{"unnest($3::text[])", "'first_copy'", "on conflict (integration, tenant, source_table, phase)",
		"status = 'due' and integrations.sync_state.due_at > now()"} {
		if !strings.Contains(sql, want) {
			t.Errorf("ensure SQL lacks %q", want)
		}
	}
	if strings.Contains(sql, "status = 'idle'") || strings.Contains(sql, "status = 'failed'") {
		t.Error("a finished or failed copy must not be restarted by a new sign-in")
	}
	if tables := q.calls[0].args[2].([]string); len(tables) != 2 || q.calls[0].args[0] != "acme" || q.calls[0].args[1] != "t1" {
		t.Errorf("args = %v", q.calls[0].args)
	}
	q.execErr = errors.New("down")
	if err := ensureSync(context.Background(), q, "acme", "t1", nil); err == nil {
		t.Error("want an error")
	}
}

func TestReconcilingSyncStateOnlyAddsMissingRowsForStoredConnections(t *testing.T) {
	q := &syncQuerier{}
	if err := reconcileSync(context.Background(), q, "acme", []string{"orders", "carts"}); err != nil {
		t.Fatal(err)
	}
	sql := strings.ToLower(q.calls[0].sql)
	for _, want := range []string{"from integrations.connections c", "cross join unnest($2::text[])", "c.integration = $1", "c.state <> 'removed'",
		"on conflict (integration, tenant, source_table, phase) do nothing"} {
		if !strings.Contains(sql, want) {
			t.Errorf("reconcile SQL lacks %q", want)
		}
	}
	for _, unwanted := range []string{"do update", "due_at = now()", "attempts = 0"} {
		if strings.Contains(sql, unwanted) {
			t.Errorf("reconcile SQL must leave existing rows alone, found %q", unwanted)
		}
	}
	if q.calls[0].args[0] != "acme" {
		t.Errorf("integration arg = %v", q.calls[0].args[0])
	}
	if tables := q.calls[0].args[1].([]string); len(tables) != 2 || tables[0] != "orders" || tables[1] != "carts" {
		t.Errorf("tables arg = %v", q.calls[0].args[1])
	}
	q.execErr = errors.New("down")
	if err := reconcileSync(context.Background(), q, "acme", nil); err == nil {
		t.Error("want an error")
	}
}

func TestClaimingSyncTakesOneDueRowPerTenantAndSkipsABusyTenant(t *testing.T) {
	q := &syncQuerier{rows: [][]any{
		{"acme", "t1", "orders", PhaseFirstCopy, "c4", 2},
		{"acme", "t2", "orders", PhaseFirstCopy, "", 0},
	}}
	got, err := claimSync(context.Background(), q, 4, 10*time.Minute)
	if err != nil || len(got) != 2 {
		t.Fatalf("claim = %v, %v", got, err)
	}
	if got[0].Cursor != "c4" || got[0].Attempts != 2 || got[0].Table != "orders" || got[1].Tenant != "t2" || got[1].Cursor != "" {
		t.Errorf("rows = %+v", got)
	}
	sql := strings.ToLower(q.calls[0].sql)
	for _, want := range []string{"distinct on (s.integration, s.tenant)", "s.phase = 'first_copy'", "s.status = 'due' and s.due_at <= now()",
		"s.status = 'running' and s.updated_at < now() - make_interval(secs => $2)", "not exists", "r.status = 'running'",
		"limit $1", "set status = 'running'", "returning"} {
		if !strings.Contains(sql, want) {
			t.Errorf("claim SQL lacks %q", want)
		}
	}
	if q.calls[0].args[0] != 4 || q.calls[0].args[1] != 600.0 {
		t.Errorf("args = %v", q.calls[0].args)
	}
}

func TestClaimingSyncFailures(t *testing.T) {
	for name, q := range map[string]*syncQuerier{
		"query": {queryErr: errors.New("down")},
		"scan":  {rows: [][]any{{}}, scanErr: errors.New("bad row")},
		"rows":  {rowsErr: errors.New("cut off")},
	} {
		if _, err := claimSync(context.Background(), q, 1, time.Second); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestSettlingASyncRowOnlyTouchesARunningRow(t *testing.T) {
	for _, sql := range []string{progressSyncSQL, finishSyncSQL, deferSyncSQL, failSyncSQL} {
		if !strings.Contains(sql, "status = 'running'") {
			t.Errorf("a settle must be guarded by the claim: %s", sql)
		}
	}
	q := &syncQuerier{}
	if err := writeSync(context.Background(), q, failSyncSQL, syncKey, "why"); err != nil {
		t.Fatal(err)
	}
	want := []any{"acme", "account-1.example.test", "orders", PhaseFirstCopy, "why"}
	for i, a := range want {
		if q.calls[0].args[i] != a {
			t.Errorf("arg %d = %v, want %v", i, q.calls[0].args[i], a)
		}
	}
	q.execErr = errors.New("down")
	if err := writeSync(context.Background(), q, failSyncSQL, syncKey, "why"); err == nil {
		t.Error("want an error")
	}
}

func TestEachSettleCarriesItsOwnValues(t *testing.T) {
	if !strings.Contains(finishSyncSQL, "status = 'idle', cursor = null") {
		t.Error("a finished copy forgets its cursor")
	}
	if !strings.Contains(progressSyncSQL, "cursor = $5, attempts = 0") {
		t.Error("a saved page restarts the failure count")
	}
	if !strings.Contains(deferSyncSQL, "status = 'due', due_at = $5, attempts = $6, last_error = $7") {
		t.Error("a deferred copy keeps its cursor and records when and why")
	}
	if !strings.Contains(failSyncSQL, "status = 'failed'") || strings.Contains(failSyncSQL, "cursor") {
		t.Error("a failed copy keeps its cursor and says why")
	}
}

func TestRetryingFailedCopiesMovesOnlyFailedFirstCopiesBackToDue(t *testing.T) {
	q := &syncQuerier{}
	n, err := retryFailed(context.Background(), q, "acme", "t1")
	if err != nil || n != 1 {
		t.Fatalf("retryFailed = %d, %v", n, err)
	}
	sql := strings.ToLower(q.calls[0].sql)
	for _, want := range []string{"status = 'due'", "attempts = 0", "last_error = null", "phase = 'first_copy'", "status = 'failed'"} {
		if !strings.Contains(sql, want) {
			t.Errorf("retry SQL lacks %q", want)
		}
	}
	if strings.Contains(sql, "cursor") {
		t.Error("the cursor must be kept so a copy resumes where it stopped")
	}
	if got, ok := q.calls[0].args[1].(*string); !ok || got == nil || *got != "t1" {
		t.Errorf("tenant arg = %v", q.calls[0].args[1])
	}
}

func TestRetryingWithNoTenantCoversEveryTenantOfTheIntegration(t *testing.T) {
	q := &syncQuerier{}
	if _, err := retryFailed(context.Background(), q, "acme", ""); err != nil {
		t.Fatal(err)
	}
	if got, ok := q.calls[0].args[1].(*string); !ok || got != nil {
		t.Errorf("tenant arg = %v, want a null", q.calls[0].args[1])
	}
	q.execErr = errors.New("down")
	if _, err := retryFailed(context.Background(), q, "acme", ""); err == nil {
		t.Error("want an error")
	}
}
