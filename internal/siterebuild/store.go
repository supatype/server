package siterebuild

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Errors the routes turn into answers.
var (
	ErrNotFound = errors.New("no such rebuild")
	ErrNotSent  = errors.New("the rebuild was never sent")
)

const (
	rebuilds = "integrations.site_rebuilds"
	stateTbl = "integrations.site_rebuild_state"
)

// Store is the two tables, on the pool the integrations store opened.
type Store struct{ pool pool }

// pool is what the store needs of a connection pool: queries, and transactions.
type pool interface {
	runner
	Begin(ctx context.Context) (pgx.Tx, error)
}

// NewStore wraps a pool whose database has the migration applied.
func NewStore(p *pgxpool.Pool) *Store { return &Store{pool: p} }

// runner is what a pool and a transaction both do.
type runner interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// inTx runs fn in one transaction.
func (s *Store) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func one(ctx context.Context, q runner, where string, args ...any) (*Row, error) {
	row, err := scanRow(q.QueryRow(ctx, `select `+rowColumns+` from `+rebuilds+` where `+where, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return row, err
}

// Pending is the row waiting to fire, or nil.
func (s *Store) Pending(ctx context.Context) (*Row, error) {
	return one(ctx, s.pool, `status = 'pending'`)
}

// Sending is the row being sent, or nil.
func (s *Store) Sending(ctx context.Context) (*Row, error) {
	return one(ctx, s.pool, `status = 'sending'`)
}

// Get is one row, or ErrNotFound.
func (s *Store) Get(ctx context.Context, id string) (*Row, error) {
	row, err := one(ctx, s.pool, `id = $1::uuid`, id)
	if err == nil && row == nil {
		return nil, ErrNotFound
	}
	return row, err
}

// List is the newest rows first.
func (s *Store) List(ctx context.Context, limit int) ([]Row, error) {
	rows, err := s.pool.Query(ctx, `select `+rowColumns+` from `+rebuilds+` order by created_at desc, id limit $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Row{}
	for rows.Next() {
		row, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *row)
	}
	return out, rows.Err()
}

// SentWindow is how many rows were sent after since, and when the oldest of them was.
func (s *Store) SentWindow(ctx context.Context, since time.Time) (int, *time.Time, error) {
	var n int
	var oldest *time.Time
	err := s.pool.QueryRow(ctx, `select count(*), min(sent_at) from `+rebuilds+` where sent_at > $1`, since).Scan(&n, &oldest)
	if oldest != nil {
		utc := oldest.UTC()
		oldest = &utc
	}
	return n, oldest, err
}

// Hold records that the pending row waits for the hourly limit until the given time.
func (s *Store) Hold(ctx context.Context, id string, until time.Time) error {
	_, err := s.pool.Exec(ctx, `update `+rebuilds+` set held_until = $2 where id = $1::uuid and status = 'pending'`, id, until)
	return err
}

// StartSending moves the pending row to sending with its first attempt.
func (s *Store) StartSending(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `update `+rebuilds+` set status = 'sending', attempts = 1, held_until = null,
		next_attempt_at = null where id = $1::uuid and status = 'pending'`, id)
	return err
}

// CountResend counts the attempt a restart makes on a row that was being sent.
func (s *Store) CountResend(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `update `+rebuilds+` set attempts = attempts + 1 where id = $1::uuid and status = 'sending'`, id)
	return err
}

// RecordRetry keeps a row sending, to try again at next, and counts that attempt.
func (s *Store) RecordRetry(ctx context.Context, id string, next time.Time, status int, reason string) error {
	_, err := s.pool.Exec(ctx, `update `+rebuilds+` set attempts = attempts + 1, next_attempt_at = $2,
		target_status = nullif($3, 0), last_error = $4 where id = $1::uuid and status = 'sending'`, id, next, status, reason)
	return err
}

// RecordSent marks a row sent, supersedes older sent rows that never deployed, and clears the failure
// count.
func (s *Store) RecordSent(ctx context.Context, id string, status int, now time.Time) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `update `+rebuilds+` set status = 'sent', sent_at = $2, target_status = $3,
			last_error = null, next_attempt_at = null where id = $1::uuid and status = 'sending'`, id, now, status); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update `+rebuilds+` set status = 'superseded' where status = 'sent' and id <> $1::uuid`, id); err != nil {
			return err
		}
		return ensureThen(ctx, tx, `consecutive_failures = 0`)
	})
}

// RecordFailed marks a row failed and counts it. It reports whether that paused the trigger.
func (s *Store) RecordFailed(ctx context.Context, id string, status int, reason, target string, now time.Time) (bool, error) {
	var paused bool
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `update `+rebuilds+` set status = 'failed', target_status = nullif($2, 0), last_error = $3,
			next_attempt_at = null where id = $1::uuid and status = 'sending'`, id, status, reason); err != nil {
			return err
		}
		if err := ensureThen(ctx, tx, `consecutive_failures = consecutive_failures + 1`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `update `+stateTbl+` set paused_at = coalesce(paused_at, case when consecutive_failures >= $1 then $2::timestamptz end),
			paused_target = case when paused_at is null and consecutive_failures >= $1 then $3 else paused_target end
			where id returning paused_at is not null`, PauseAfter, now, target).Scan(&paused)
	})
	return paused, err
}

// ensureThen makes sure the state row exists, then sets its columns.
func ensureThen(ctx context.Context, q runner, set string) error {
	if err := ensureState(ctx, q); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `update `+stateTbl+` set `+set+`, updated_at = now() where id`)
	return err
}

func ensureState(ctx context.Context, q runner) error {
	_, err := q.Exec(ctx, `insert into `+stateTbl+` (id) values (true) on conflict do nothing`)
	return err
}

// ExpireNoDeploy turns sent rows that never saw a deployment into no_deploy.
func (s *Store) ExpireNoDeploy(ctx context.Context, now time.Time) error {
	_, err := s.pool.Exec(ctx, `update `+rebuilds+` set status = 'no_deploy' where status = 'sent' and sent_at < $1`, now.Add(-NoDeployAfter))
	return err
}

// Prune keeps the newest KeepRows rows, and never a row still in flight.
func (s *Store) Prune(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `delete from `+rebuilds+` where status not in ('pending', 'sending') and id not in
		(select id from `+rebuilds+` order by created_at desc, id limit $1)`, KeepRows)
	return err
}

// MarkDeployed records that a version is serving. A row that was sent, superseded or expired takes it;
// one already deployed keeps its first version, so the call is safe to repeat. A row never sent is
// ErrNotSent.
func (s *Store) MarkDeployed(ctx context.Context, id, version string, now time.Time) (*Row, error) {
	row, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	switch row.Status {
	case StatusDeployed:
		return row, nil
	case StatusSent, StatusSuperseded, StatusNoDeploy:
	default:
		return nil, ErrNotSent
	}
	if _, err := s.pool.Exec(ctx, `update `+rebuilds+` set status = 'deployed', deployment_version = $2, deployed_at = $3
		where id = $1::uuid and status in ('sent', 'superseded', 'no_deploy')`, id, version, now); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// LoadState reads the trigger's state, creating the row when it is the first read.
func (s *Store) LoadState(ctx context.Context) (State, error) {
	if err := ensureState(ctx, s.pool); err != nil {
		return State{}, err
	}
	var st State
	var lsn *string
	err := s.pool.QueryRow(ctx, `select folded_through_lsn::text, consecutive_failures, paused_at, paused_target, next_visible_at from `+stateTbl+` where id`).
		Scan(&lsn, &st.ConsecutiveFailures, &st.PausedAt, &st.PausedTarget, &st.NextVisibleAt)
	if lsn != nil {
		st.FoldedThroughLSN = *lsn
	}
	if st.PausedAt != nil {
		utc := st.PausedAt.UTC()
		st.PausedAt = &utc
	}
	if st.NextVisibleAt != nil {
		utc := st.NextVisibleAt.UTC()
		st.NextVisibleAt = &utc
	}
	return st, err
}

// ClearPaused resumes sending and forgets the failures that paused it.
func (s *Store) ClearPaused(ctx context.Context) error {
	return ensureThen(ctx, s.pool, `paused_at = null, paused_target = null, consecutive_failures = 0`)
}

// SetNextVisible records the next future visibleAt, or none.
func (s *Store) SetNextVisible(ctx context.Context, at *time.Time) error {
	if err := ensureState(ctx, s.pool); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `update `+stateTbl+` set next_visible_at = $1, updated_at = now() where id`, at)
	return err
}

func wrap(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("site rebuilds: %s: %w", what, err)
}
