package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Phases of a sync, as the sync_state.phase column holds them.
const (
	PhaseFirstCopy = "first_copy"
	PhaseChanges   = "changes"
	PhaseSweep     = "sweep"
	PhaseCatchUp   = "catch_up"
)

// Sync states, as the sync_state.status column holds them.
const (
	SyncDue     = "due"
	SyncRunning = "running"
	SyncIdle    = "idle"
	SyncFailed  = "failed"
)

// SyncKey names one row of integrations.sync_state.
type SyncKey struct {
	Integration string
	Tenant      string
	Table       string
	Phase       string
}

// SyncRow is a claimed sync_state row. Cursor is where the last saved page ended, empty at the
// start. Attempts counts consecutive transient failures.
type SyncRow struct {
	SyncKey
	Cursor   string
	Attempts int
}

const (
	// ensureSyncSQL makes the first copy of each table due now. A row that exists is left alone, except
	// one that is waiting (due later, after a stop or a backoff): a new sign-in pulls it forward.
	ensureSyncSQL = `insert into integrations.sync_state (integration, tenant, source_table, phase)
		select $1, $2, t, 'first_copy' from unnest($3::text[]) as t
		on conflict (integration, tenant, source_table, phase) do update
		   set due_at = now(), attempts = 0, updated_at = now()
		 where integrations.sync_state.status = 'due' and integrations.sync_state.due_at > now()`

	// reconcileSyncSQL adds the first copy of each table for every connection of an integration that
	// has no row yet. Existing rows keep their state, cursor and clock, so a deferred retry is not
	// pulled forward and a finished copy is not repeated.
	reconcileSyncSQL = `insert into integrations.sync_state (integration, tenant, source_table, phase)
		select c.integration, c.tenant, t.source_table, 'first_copy'
		  from integrations.connections c
		  cross join unnest($2::text[]) as t(source_table)
		 where c.integration = $1 and c.state <> 'removed'
		on conflict (integration, tenant, source_table, phase) do nothing`

	// claimTemplate picks the first due row of each tenant that has no sync running (of any phase), and
	// marks it running. A running row not touched for a lease is a sync whose worker died: it is due
	// again. Callers hold the leader lock, so no row locks are needed. {phase} is the filter on the
	// phase: the first copy, or the periodic phases (ClaimPhases).
	claimTemplate = `with picked as (
		select distinct on (s.integration, s.tenant) s.integration, s.tenant, s.source_table, s.phase
		  from integrations.sync_state s
		 where {phase}
		   and ((s.status = 'due' and s.due_at <= now())
		     or (s.status = 'running' and s.updated_at < now() - make_interval(secs => $2)))
		   and not exists (
		     select 1 from integrations.sync_state r
		      where r.integration = s.integration and r.tenant = s.tenant and r.status = 'running'
		        and r.updated_at >= now() - make_interval(secs => $2))
		 order by s.integration, s.tenant, s.due_at, s.source_table
		 limit $1)
		update integrations.sync_state u
		   set status = 'running', updated_at = now()
		  from picked p
		 where u.integration = p.integration and u.tenant = p.tenant
		   and u.source_table = p.source_table and u.phase = p.phase
		returning u.integration, u.tenant, u.source_table, u.phase, coalesce(u.cursor, ''), u.attempts`

	progressSyncSQL = `update integrations.sync_state set cursor = $5, attempts = 0, updated_at = now()
		where integration = $1 and tenant = $2 and source_table = $3 and phase = $4 and status = 'running'`
	finishSyncSQL = `update integrations.sync_state
		set status = 'idle', cursor = null, attempts = 0, last_error = null, updated_at = now()
		where integration = $1 and tenant = $2 and source_table = $3 and phase = $4 and status = 'running'`
	deferSyncSQL = `update integrations.sync_state
		set status = 'due', due_at = $5, attempts = $6, last_error = $7, updated_at = now()
		where integration = $1 and tenant = $2 and source_table = $3 and phase = $4 and status = 'running'`
	failSyncSQL = `update integrations.sync_state
		set status = 'failed', last_error = $5, updated_at = now()
		where integration = $1 and tenant = $2 and source_table = $3 and phase = $4 and status = 'running'`
)

var (
	claimSyncSQL   = strings.Replace(claimTemplate, "{phase}", "s.phase = 'first_copy'", 1)
	claimPhasesSQL = strings.Replace(claimTemplate, "{phase}", "s.phase = any($3::text[])", 1)
)

// EnsureSyncState makes the first copy of tables due now for a tenant that just got a connection.
func (s *Store) EnsureSyncState(ctx context.Context, integration, tenant string, tables []string) error {
	return ensureSync(ctx, s.pool, integration, tenant, tables)
}

// EnsureMissingSyncState inserts the first copy of each table for every stored connection of an
// integration that has no row for it yet. Existing rows are left as they are, including their cursor,
// backoff and finished state.
func (s *Store) EnsureMissingSyncState(ctx context.Context, integration string, tables []string) error {
	return reconcileSync(ctx, s.pool, integration, tables)
}

func reconcileSync(ctx context.Context, q querier, integration string, tables []string) error {
	if _, err := q.Exec(ctx, reconcileSyncSQL, integration, tables); err != nil {
		return fmt.Errorf("integrations store: reconcile sync state: %w", err)
	}
	return nil
}

func ensureSync(ctx context.Context, q querier, integration, tenant string, tables []string) error {
	if _, err := q.Exec(ctx, ensureSyncSQL, integration, tenant, tables); err != nil {
		return fmt.Errorf("integrations store: ensure sync state: %w", err)
	}
	return nil
}

// ClaimSync takes up to limit due rows, at most one per tenant, and marks them running.
func (s *Store) ClaimSync(ctx context.Context, limit int, lease time.Duration) ([]SyncRow, error) {
	return claimSync(ctx, s.pool, limit, lease)
}

func claimSync(ctx context.Context, q querier, limit int, lease time.Duration) ([]SyncRow, error) {
	return claimRows(ctx, q, claimSyncSQL, limit, lease.Seconds())
}

// claimRows runs a claim statement and reads the rows it took.
func claimRows(ctx context.Context, q querier, sql string, args ...any) ([]SyncRow, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("integrations store: claim sync: %w", err)
	}
	defer rows.Close()
	var out []SyncRow
	for rows.Next() {
		var r SyncRow
		if err := rows.Scan(&r.Integration, &r.Tenant, &r.Table, &r.Phase, &r.Cursor, &r.Attempts); err != nil {
			return nil, fmt.Errorf("integrations store: read claimed sync row: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("integrations store: claim sync: %w", err)
	}
	return out, nil
}

// ErrNotRunning is the answer to a run whose row is no longer its own: it was started again from the
// beginning, or removed with its connection. The run has to stop.
var ErrNotRunning = errors.New("integrations store: this sync was replaced or removed")

// SaveSyncProgress records the cursor after a page was saved. It also counts as the copy still
// being alive, so a long copy is not taken over. It answers ErrNotRunning when the row is not running.
func (s *Store) SaveSyncProgress(ctx context.Context, k SyncKey, cursor string) error {
	changed, err := execSync(ctx, s.pool, progressSyncSQL, k, cursor)
	if err == nil && changed == 0 {
		return ErrNotRunning
	}
	return err
}

// FinishSync marks a copy complete.
func (s *Store) FinishSync(ctx context.Context, k SyncKey) error {
	return writeSync(ctx, s.pool, finishSyncSQL, k)
}

// DeferSync puts a copy back to due at next, keeping its cursor, with the failures so far and the
// reason it stopped.
func (s *Store) DeferSync(ctx context.Context, k SyncKey, next time.Time, attempts int, reason string) error {
	return writeSync(ctx, s.pool, deferSyncSQL, k, next, attempts, reason)
}

// FailSync marks a copy failed with the reason. It stays failed until someone resets it.
func (s *Store) FailSync(ctx context.Context, k SyncKey, reason string) error {
	return writeSync(ctx, s.pool, failSyncSQL, k, reason)
}

func writeSync(ctx context.Context, q querier, sql string, k SyncKey, extra ...any) error {
	_, err := execSync(ctx, q, sql, k, extra...)
	return err
}

// execSync runs a write to one sync row and returns how many rows it changed.
func execSync(ctx context.Context, q querier, sql string, k SyncKey, extra ...any) (int64, error) {
	args := append([]any{k.Integration, k.Tenant, k.Table, k.Phase}, extra...)
	tag, err := q.Exec(ctx, sql, args...)
	if err != nil {
		return 0, fmt.Errorf("integrations store: update sync state: %w", err)
	}
	return tag.RowsAffected(), nil
}

// retryFailedSQL puts failed first copies back to due now with their attempts reset. The cursor is
// kept, so a copy resumes where it stopped. $2 is the tenant, or null for every tenant of the
// integration.
const retryFailedSQL = `update integrations.sync_state
	set status = 'due', due_at = now(), attempts = 0, last_error = null, updated_at = now()
	where integration = $1 and phase = 'first_copy' and status = 'failed'
	  and ($2::text is null or tenant = $2)`

// RetryFailedCopies puts the failed first copies of an integration back to due, for one tenant or,
// when tenant is empty, for every tenant. It returns how many rows it moved.
func (s *Store) RetryFailedCopies(ctx context.Context, integration, tenant string) (int64, error) {
	return retryFailed(ctx, s.pool, integration, tenant)
}

func retryFailed(ctx context.Context, q querier, integration, tenant string) (int64, error) {
	var only *string
	if tenant != "" {
		only = &tenant
	}
	tag, err := q.Exec(ctx, retryFailedSQL, integration, only)
	if err != nil {
		return 0, fmt.Errorf("integrations store: retry failed copies: %w", err)
	}
	return tag.RowsAffected(), nil
}
