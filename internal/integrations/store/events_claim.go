package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Event states, as the events.state column holds them.
const (
	EventPending    = "pending"
	EventProcessing = "processing"
	EventDone       = "done"
	EventFailed     = "failed"
	EventDead       = "dead"
)

// leaderLockKey is the advisory lock key of the work that only one replica should do at a time.
const leaderLockKey = "supatype.integrations.leader"

// Event is one claimed row of integrations.events.
type Event struct {
	ID          int64
	Integration string
	EventID     string
	Topic       string
	Tenant      string
	Headers     map[string]string
	Body        json.RawMessage
	// Attempts counts this attempt: a claim adds one.
	Attempts int
}

// querier is the part of a pool or a transaction the claim statements need.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// claimEventsSQL moves due rows to processing in one statement. The inner select takes row locks
// with SKIP LOCKED, so two workers (on one replica or on two) never receive the same row. A row left
// in processing by a worker that died is due again once its lease ran out.
const claimEventsSQL = `
update integrations.events e
   set state = 'processing', attempts = e.attempts + 1, locked_until = now() + make_interval(secs => $2)
 where e.id in (
   select id from integrations.events
    where (state in ('pending', 'failed') and next_attempt_at <= now())
       or (state = 'processing' and locked_until < now())
    order by next_attempt_at, id
    limit $1
    for update skip locked)
returning e.id, e.integration, e.event_id, e.topic, e.tenant, e.headers, e.body, e.attempts`

// ClaimEvents takes up to limit due events for this worker and leases them for lease.
func (s *Store) ClaimEvents(ctx context.Context, limit int, lease time.Duration) ([]Event, error) {
	return claimEvents(ctx, s.pool, limit, lease)
}

func claimEvents(ctx context.Context, q querier, limit int, lease time.Duration) ([]Event, error) {
	rows, err := q.Query(ctx, claimEventsSQL, limit, lease.Seconds())
	if err != nil {
		return nil, fmt.Errorf("integrations store: claim events: %w", err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var ev Event
		if err := rows.Scan(&ev.ID, &ev.Integration, &ev.EventID, &ev.Topic, &ev.Tenant, &ev.Headers, &ev.Body, &ev.Attempts); err != nil {
			return nil, fmt.Errorf("integrations store: read claimed event: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("integrations store: claim events: %w", err)
	}
	return out, nil
}

const (
	completeEventSQL = `update integrations.events
		set state = 'done', processed_at = now(), locked_until = null, last_error = null
		where id = $1 and state = 'processing'`
	retryEventSQL = `update integrations.events
		set state = 'failed', next_attempt_at = $2, locked_until = null, last_error = $3
		where id = $1 and state = 'processing'`
	killEventSQL = `update integrations.events
		set state = 'dead', processed_at = now(), locked_until = null, last_error = $2
		where id = $1 and state = 'processing'`
)

// CompleteEvent marks a claimed event done.
func (s *Store) CompleteEvent(ctx context.Context, id int64) error {
	return writeEvent(ctx, s.pool, completeEventSQL, id)
}

// RetryEvent leaves a claimed event failed, to be claimed again at next. reason is stored.
func (s *Store) RetryEvent(ctx context.Context, id int64, next time.Time, reason string) error {
	return writeEvent(ctx, s.pool, retryEventSQL, id, next, reason)
}

// KillEvent gives a claimed event up: it is dead until someone replays it. reason is stored.
func (s *Store) KillEvent(ctx context.Context, id int64, reason string) error {
	return writeEvent(ctx, s.pool, killEventSQL, id, reason)
}

func writeEvent(ctx context.Context, q querier, sql string, args ...any) error {
	if _, err := q.Exec(ctx, sql, args...); err != nil {
		return fmt.Errorf("integrations store: update event: %w", err)
	}
	return nil
}

// ReplayFilter picks the events to put back to pending: the listed ids, or every event of an
// integration in one state.
type ReplayFilter struct {
	IDs         []int64
	Integration string
	State       string
}

const (
	replayByIDSQL = `update integrations.events
		set state = 'pending', attempts = 0, next_attempt_at = now(), locked_until = null,
		    processed_at = null, last_error = null
		where id = any($1) and state in ('failed', 'dead', 'done')`
	replayByStateSQL = `update integrations.events
		set state = 'pending', attempts = 0, next_attempt_at = now(), locked_until = null,
		    processed_at = null, last_error = null
		where integration = $1 and state = $2`
)

// ReplayEvents sets the picked events back to pending with no attempts, and reports how many it
// moved. An event that is pending or being processed is left alone.
func (s *Store) ReplayEvents(ctx context.Context, f ReplayFilter) (int64, error) {
	return replayEvents(ctx, s.pool, f)
}

func replayEvents(ctx context.Context, q querier, f ReplayFilter) (int64, error) {
	var (
		tag pgconn.CommandTag
		err error
	)
	if len(f.IDs) > 0 {
		tag, err = q.Exec(ctx, replayByIDSQL, f.IDs)
	} else {
		tag, err = q.Exec(ctx, replayByStateSQL, f.Integration, f.State)
	}
	if err != nil {
		return 0, fmt.Errorf("integrations store: replay events: %w", err)
	}
	return tag.RowsAffected(), nil
}

const purgeEventsSQL = `delete from integrations.events where id in (
	select id from integrations.events
	 where (state = 'done' and processed_at < $1) or (state = 'dead' and processed_at < $2)
	 limit $3)`

// PurgeEvents deletes done events processed before doneBefore and dead events processed before
// deadBefore, in batches, and reports how many went.
func (s *Store) PurgeEvents(ctx context.Context, doneBefore, deadBefore time.Time, batch int) (int64, error) {
	return purgeEvents(ctx, s.pool, doneBefore, deadBefore, batch)
}

func purgeEvents(ctx context.Context, q querier, doneBefore, deadBefore time.Time, batch int) (int64, error) {
	var total int64
	for {
		tag, err := q.Exec(ctx, purgeEventsSQL, doneBefore, deadBefore, batch)
		if err != nil {
			return total, fmt.Errorf("integrations store: purge events: %w", err)
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < int64(batch) {
			return total, nil
		}
	}
}

// lockConn is a connection that holds a session level advisory lock while work runs.
type lockConn interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// WithLeader runs fn only when this replica gets the leader lock, and reports whether it did. The
// lock is held on one connection for the length of fn and released after it.
func (s *Store) WithLeader(ctx context.Context, fn func(context.Context) error) (bool, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("integrations store: leader connection: %w", err)
	}
	defer conn.Release()
	return withLock(ctx, conn, fn)
}

func withLock(ctx context.Context, c lockConn, fn func(context.Context) error) (bool, error) {
	var got bool
	if err := c.QueryRow(ctx, "select pg_try_advisory_lock(hashtext($1))", leaderLockKey).Scan(&got); err != nil {
		return false, fmt.Errorf("integrations store: leader lock: %w", err)
	}
	if !got {
		return false, nil
	}
	runErr := fn(ctx)
	// The lock must go even when ctx ended, so the release does not use it.
	_, unlockErr := c.Exec(context.WithoutCancel(ctx), "select pg_advisory_unlock(hashtext($1))", leaderLockKey)
	return true, errors.Join(runErr, unlockErr)
}
