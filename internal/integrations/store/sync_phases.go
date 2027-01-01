package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

var errSweepNotRunning = errors.New("integrations store: start sweep: the sync row is not running")

// PeriodicPhases are the phases that repeat on a clock: the nightly changes and the weekly sweep that
// follow a first copy, and the catch-up a hook does.
var PeriodicPhases = []string{PhaseChanges, PhaseSweep, PhaseCatchUp}

const (
	// followUpSQL adds the periodic row of a model for every tenant whose first copy is done. A row that
	// exists is left alone, so running it every pass costs one cheap statement.
	followUpSQL = `insert into integrations.sync_state (integration, tenant, source_table, phase, due_at, cursor)
		select f.integration, f.tenant, f.source_table, $3::text, $4::timestamptz, nullif($5::text, '')
		  from integrations.sync_state f
		 where f.integration = $1 and f.source_table = $2 and f.phase = 'first_copy' and f.status = 'idle'
		on conflict (integration, tenant, source_table, phase) do nothing`

	// completePhaseSQL ends a periodic run: the row waits for its next turn, keeping in cursor the
	// high-water mark of a changes run, or the place a catch-up starts from next time.
	completePhaseSQL = `update integrations.sync_state
		set status = 'due', due_at = $5, cursor = nullif($6::text, ''), attempts = 0, last_error = null,
		    run_id = null, completed_at = now(), updated_at = now()
		where integration = $1 and tenant = $2 and source_table = $3 and phase = $4 and status = 'running'`

	touchSyncSQL = `update integrations.sync_state set updated_at = now()
		where integration = $1 and tenant = $2 and source_table = $3 and phase = $4 and status = 'running'`

	// startSweepSQL gives a sweep a fresh run id, dropping what a run that was cut short left behind.
	startSweepSQL = `with old as (
		select run_id from integrations.sync_state
		 where integration = $1 and tenant = $2 and source_table = $3 and phase = $4 and run_id is not null),
		gone as (delete from integrations.sweep_seen where run_id in (select run_id from old))
		update integrations.sync_state set run_id = gen_random_uuid(), updated_at = now()
		where integration = $1 and tenant = $2 and source_table = $3 and phase = $4 and status = 'running'
		returning run_id::text`

	addSeenSQL = `insert into integrations.sweep_seen (run_id, external_id)
		select $1::uuid, unnest($2::text[]) on conflict do nothing`
	unseenSQL = `select t.id from unnest($2::text[]) as t(id)
		where not exists (select 1 from integrations.sweep_seen s where s.run_id = $1::uuid and s.external_id = t.id)`
	clearSeenSQL = `delete from integrations.sweep_seen where run_id = $1::uuid`
)

// ClaimPhases takes up to limit due rows of the given phases, at most one per tenant and none for a
// tenant with a sync running, and marks them running.
func (s *Store) ClaimPhases(ctx context.Context, phases []string, limit int, lease time.Duration) ([]SyncRow, error) {
	return claimRows(ctx, s.pool, claimPhasesSQL, limit, lease.Seconds(), phases)
}

// ScheduleFollowUp makes a periodic phase of a model due at due for every tenant whose first copy is
// done and that has no such row yet. cursor is the starting high-water mark, empty for none.
func (s *Store) ScheduleFollowUp(ctx context.Context, integration, table, phase string, due time.Time, cursor string) error {
	if _, err := s.pool.Exec(ctx, followUpSQL, integration, table, phase, due, cursor); err != nil {
		return fmt.Errorf("integrations store: schedule %s: %w", phase, err)
	}
	return nil
}

// CompletePhase ends a periodic run and sets when the next one is due. cursor is kept for the next run.
func (s *Store) CompletePhase(ctx context.Context, k SyncKey, next time.Time, cursor string) error {
	return writeSync(ctx, s.pool, completePhaseSQL, k, next, cursor)
}

// TouchSync marks a running sync as alive without moving its place, so a long run is not taken over.
func (s *Store) TouchSync(ctx context.Context, k SyncKey) error {
	return writeSync(ctx, s.pool, touchSyncSQL, k)
}

// StartSweep begins a sweep run and returns its id. The seen ids of an earlier, unfinished run of the
// same sweep are dropped.
func (s *Store) StartSweep(ctx context.Context, k SyncKey) (string, error) {
	ids, err := queryStrings(ctx, s.pool, startSweepSQL, k.Integration, k.Tenant, k.Table, k.Phase)
	if err != nil {
		return "", err
	}
	if len(ids) != 1 {
		return "", errSweepNotRunning
	}
	return ids[0], nil
}

// AddSweepSeen records ids the outside service still holds, for one sweep run.
func (s *Store) AddSweepSeen(ctx context.Context, runID string, ids []string) error {
	if _, err := s.pool.Exec(ctx, addSeenSQL, runID, ids); err != nil {
		return fmt.Errorf("integrations store: record seen ids: %w", err)
	}
	return nil
}

// SweepUnseen returns those of ids that the run did not see.
func (s *Store) SweepUnseen(ctx context.Context, runID string, ids []string) ([]string, error) {
	return queryStrings(ctx, s.pool, unseenSQL, runID, ids)
}

// ClearSweepSeen forgets everything a sweep run saw.
func (s *Store) ClearSweepSeen(ctx context.Context, runID string) error {
	if _, err := s.pool.Exec(ctx, clearSeenSQL, runID); err != nil {
		return fmt.Errorf("integrations store: clear seen ids: %w", err)
	}
	return nil
}

// queryStrings runs a statement whose single column is text.
func queryStrings(ctx context.Context, q querier, sql string, args ...any) ([]string, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("integrations store: query: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("integrations store: read row: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("integrations store: query: %w", err)
	}
	return out, nil
}
