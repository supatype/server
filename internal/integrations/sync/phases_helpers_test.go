package sync

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// stringRows is a query's answer: one text column.
type stringRows struct {
	pgx.Rows
	db   *fakeDB
	vals []string
	at   int
}

func (r *stringRows) Next() bool { r.at++; return r.at < len(r.vals) }
func (r *stringRows) Close()     {}
func (r *stringRows) Err() error { return r.db.rowsErr }
func (r *stringRows) Scan(dest ...any) error {
	if r.db.scanErr != nil {
		return r.db.scanErr
	}
	*(dest[0].(*string)) = r.vals[r.at]
	return nil
}

func (t *fakeTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	t.db.mu.Lock()
	s := stmt{sql: sql, args: args}
	t.db.stmts = append(t.db.stmts, s)
	query := t.db.query
	t.db.mu.Unlock()
	if query == nil {
		return &stringRows{db: t.db, at: -1}, nil
	}
	vals, err := query(s)
	if err != nil {
		return nil, err
	}
	return &stringRows{db: t.db, vals: vals, at: -1}, nil
}

// localIDs answers the sweep's id listing from a fixed set: the ids after the first argument, up to
// the second, in text order.
func localIDsFrom(ids ...string) func(stmt) ([]string, error) {
	sorted := append([]string{}, ids...)
	sort.Strings(sorted)
	return func(s stmt) ([]string, error) {
		var out []string
		for _, id := range sorted {
			if id > s.args[0].(string) && len(out) < s.args[1].(int) {
				out = append(out, id)
			}
		}
		return out, nil
	}
}

// phaseRow is a sync_state row of any phase and how it stands.
type phaseRow struct {
	store.SyncRow
	status string
	due    time.Time
	reason string
}

type scheduleCall struct {
	integration, table, phase string
	due                       time.Time
	cursor                    string
}

// fakePhases is the sync_state table for the periodic phases, and the seen ids of a sweep. It
// answers a claim as the real statement does: due rows only, one per tenant, none for a tenant with a
// row running.
type fakePhases struct {
	mu        gosync.Mutex
	now       time.Time
	leader    bool
	rows      []*phaseRow
	done      []string // tenants whose first copy is idle
	scheduled []scheduleCall
	seen      map[string]map[string]bool
	runs      int
	cleared   []string
	touches   int
	claims    int

	claimErr, scheduleErr, completeErr, touchErr, startErr, addErr, unseenErr, clearErr error
}

func newFakePhases() *fakePhases {
	return &fakePhases{now: t0, leader: true, seen: map[string]map[string]bool{}}
}

func (f *fakePhases) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakePhases) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func (f *fakePhases) find(k store.SyncKey) *phaseRow {
	for _, r := range f.rows {
		if r.SyncKey == k {
			return r
		}
	}
	return nil
}

func (f *fakePhases) add(phase, tenant, table, cursor string) *phaseRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	row := &phaseRow{
		SyncRow: store.SyncRow{SyncKey: store.SyncKey{Integration: "acme", Tenant: tenant, Table: table, Phase: phase}, Cursor: cursor},
		status:  store.SyncDue, due: f.now,
	}
	f.rows = append(f.rows, row)
	return row
}

func (f *fakePhases) EnsureSyncState(context.Context, string, string, []string) error { return nil }
func (f *fakePhases) EnsureMissingSyncState(context.Context, string, []string) error  { return nil }
func (f *fakePhases) ClaimSync(context.Context, int, time.Duration) ([]store.SyncRow, error) {
	return nil, nil
}
func (f *fakePhases) SaveSyncProgress(context.Context, store.SyncKey, string) error { return nil }
func (f *fakePhases) FinishSync(context.Context, store.SyncKey) error               { return nil }

func (f *fakePhases) WithLeader(ctx context.Context, fn func(context.Context) error) (bool, error) {
	if !f.leader {
		return false, nil
	}
	return true, fn(ctx)
}

func (f *fakePhases) DeferSync(_ context.Context, k store.SyncKey, next time.Time, attempts int, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	row := f.find(k)
	row.status, row.due, row.Attempts, row.reason = store.SyncDue, next, attempts, reason
	return nil
}

func (f *fakePhases) FailSync(_ context.Context, k store.SyncKey, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	row := f.find(k)
	row.status, row.reason = store.SyncFailed, reason
	return nil
}

func (f *fakePhases) ClaimPhases(_ context.Context, phases []string, limit int, _ time.Duration) ([]store.SyncRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims++
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	busy := map[string]bool{}
	for _, r := range f.rows {
		if r.status == store.SyncRunning {
			busy[r.Tenant] = true
		}
	}
	var out []store.SyncRow
	for _, r := range f.rows {
		listed := false
		for _, p := range phases {
			listed = listed || p == r.Phase
		}
		if len(out) == limit || !listed || r.status != store.SyncDue || r.due.After(f.now) || busy[r.Tenant] {
			continue
		}
		busy[r.Tenant] = true
		r.status = store.SyncRunning
		out = append(out, r.SyncRow)
	}
	return out, nil
}

func (f *fakePhases) ScheduleFollowUp(_ context.Context, integration, table, phase string, due time.Time, cursor string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.scheduleErr != nil {
		return f.scheduleErr
	}
	f.scheduled = append(f.scheduled, scheduleCall{integration, table, phase, due, cursor})
	for _, tenant := range f.done {
		k := store.SyncKey{Integration: integration, Tenant: tenant, Table: table, Phase: phase}
		if f.find(k) == nil {
			f.rows = append(f.rows, &phaseRow{SyncRow: store.SyncRow{SyncKey: k, Cursor: cursor}, status: store.SyncDue, due: due})
		}
	}
	return nil
}

func (f *fakePhases) CompletePhase(_ context.Context, k store.SyncKey, next time.Time, cursor string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.completeErr != nil {
		return f.completeErr
	}
	row := f.find(k)
	row.status, row.due, row.Cursor, row.Attempts, row.reason = store.SyncDue, next, cursor, 0, ""
	return nil
}

func (f *fakePhases) TouchSync(context.Context, store.SyncKey) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touches++
	return f.touchErr
}

func (f *fakePhases) StartSweep(context.Context, store.SyncKey) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return "", f.startErr
	}
	f.runs++
	id := fmt.Sprintf("run-%d", f.runs)
	f.seen[id] = map[string]bool{}
	return id, nil
}

func (f *fakePhases) AddSweepSeen(_ context.Context, runID string, ids []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addErr != nil {
		return f.addErr
	}
	for _, id := range ids {
		f.seen[runID][id] = true
	}
	return nil
}

func (f *fakePhases) SweepUnseen(_ context.Context, runID string, ids []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unseenErr != nil {
		return nil, f.unseenErr
	}
	var out []string
	for _, id := range ids {
		if !f.seen[runID][id] {
			out = append(out, id)
		}
	}
	return out, nil
}

func (f *fakePhases) ClearSweepSeen(_ context.Context, runID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared = append(f.cleared, runID)
	delete(f.seen, runID)
	return f.clearErr
}

// phaseRig is a runner over fakes with the periodic phases switched on.
type phaseRig struct {
	r      *Runner
	st     *fakePhases
	db     *fakeDB
	caller *fakeCaller
	logs   *logtest.Hook
	mu     gosync.Mutex
	slept  []time.Duration
}

func newPhaseRig(set *spec.Set) *phaseRig {
	rg := &phaseRig{st: newFakePhases(), db: &fakeDB{}, caller: &fakeCaller{}}
	logger, hook := logtest.NewNullLogger()
	rg.logs = hook
	rg.r = NewRunner(RunnerConfig{
		Store: rg.st, Phases: rg.st, DB: rg.db, Set: func() *spec.Set { return set }, Caller: rg.caller, Schema: "workspace",
		Now: rg.st.clock,
		Sleep: func(_ context.Context, d time.Duration) error {
			rg.mu.Lock()
			defer rg.mu.Unlock()
			rg.slept = append(rg.slept, d)
			return nil
		},
		Log: logrus.NewEntry(logger),
	})
	return rg
}

func (rg *phaseRig) tick(t *testing.T) {
	t.Helper()
	if _, err := rg.r.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
}

// reply sets what the outside service answers, call after call.
func (rg *phaseRig) reply(fn func(callRecord) (*pacing.Response, error)) { rg.caller.reply = fn }

func status(code int) func(callRecord) (*pacing.Response, error) {
	return func(callRecord) (*pacing.Response, error) {
		return &pacing.Response{Status: code, Header: http.Header{}}, nil
	}
}

// deletes are the DELETE statements a rig's database received, in order.
func deletes(db *fakeDB) []stmt {
	var out []stmt
	for _, s := range db.writes() {
		if strings.HasPrefix(s.sql, "DELETE FROM") {
			out = append(out, s)
		}
	}
	return out
}

func logged(rg *phaseRig, substr string) bool {
	for _, e := range rg.logs.AllEntries() {
		if strings.Contains(e.Message, substr) {
			return true
		}
	}
	return false
}
