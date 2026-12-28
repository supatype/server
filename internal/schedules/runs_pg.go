package schedules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/serverdb"
)

// PgRunStore keeps job runs in integrations.job_runs, on the project database the server already
// owns through the integrations schema.
type PgRunStore struct {
	pool *pgxpool.Pool
}

// OpenPgRunStore opens the project database and applies the integrations migrations, so the run
// tables exist before the scheduler starts writing.
func OpenPgRunStore(ctx context.Context, dsn string) (*PgRunStore, error) {
	st, err := store.Open(ctx, dsn)
	if err != nil {
		return nil, err
	}
	set, err := store.Migrations()
	if err != nil {
		st.Close()
		return nil, err
	}
	if err := serverdb.Migrate(ctx, st.Pool(), set); err != nil {
		st.Close()
		return nil, fmt.Errorf("job runs: %w", err)
	}
	return &PgRunStore{pool: st.Pool()}, nil
}

// NewPgRunStore wraps a pool whose database already has the migration applied.
func NewPgRunStore(p *pgxpool.Pool) *PgRunStore { return &PgRunStore{pool: p} }

func (s *PgRunStore) StartRun(ctx context.Context, jobName, trigger string, at time.Time) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx, `insert into integrations.job_runs
		(job_name, trigger_kind, status, started_at) values ($1, $2, 'running', $3) returning id`,
		jobName, trigger, at.UTC()).Scan(&id)
	return id, err
}

func (s *PgRunStore) FinishRun(ctx context.Context, id int64, at time.Time, res Result, durationMs int64) error {
	status := res.Outcome
	if status == "" {
		status = OutcomeError
	}
	var detail []byte
	if res.Detail != nil {
		encoded, err := json.Marshal(res.Detail)
		if err != nil {
			return err
		}
		detail = encoded
	}
	var statusCode *int
	if res.Status != 0 {
		code := res.Status
		statusCode = &code
	}
	_, err := s.pool.Exec(ctx, `update integrations.job_runs
		set status = $2, finished_at = $3, duration_ms = $4, http_status = $5, error = nullif($6, ''), detail = $7
		where id = $1 and status = 'running'`,
		id, status, at.UTC(), durationMs, statusCode, res.Reason, detail)
	return err
}

func (s *PgRunStore) RecordSkipped(ctx context.Context, jobName, trigger string, at time.Time, reason string) error {
	_, err := s.pool.Exec(ctx, `insert into integrations.job_runs
		(job_name, trigger_kind, status, started_at, finished_at, duration_ms, error)
		values ($1, $2, 'skipped', $3, $3, 0, nullif($4, ''))`,
		jobName, trigger, at.UTC(), reason)
	return err
}

func (s *PgRunStore) LastRun(ctx context.Context, jobName string) (*LastResult, error) {
	var res LastResult
	var status string
	var at time.Time
	var duration int64
	var code *int
	var reason *string
	err := s.pool.QueryRow(ctx, `select status, trigger_kind, started_at, duration_ms, http_status, error
		from integrations.job_runs
		where job_name = $1 and status <> 'running'
		order by id desc limit 1`, jobName).
		Scan(&status, &res.Trigger, &at, &duration, &code, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	res.Result = Result{Outcome: status, Reason: derefString(reason)}
	if code != nil {
		res.Result.Status = *code
	}
	res.At = at.UTC()
	res.DurationMs = duration
	return &res, nil
}

func (s *PgRunStore) Runs(ctx context.Context, jobName string, limit int, before int64) ([]RunRecord, error) {
	rows, err := s.pool.Query(ctx, `select id, job_name, trigger_kind, status, started_at, finished_at,
		duration_ms, http_status, error, detail
		from integrations.job_runs
		where job_name = $1 and ($2::bigint = 0 or id < $2)
		order by id desc limit $3`, jobName, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RunRecord{}
	for rows.Next() {
		rec, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func scanRun(rows pgx.Rows) (RunRecord, error) {
	var rec RunRecord
	var code *int
	var reason *string
	var detail []byte
	if err := rows.Scan(&rec.ID, &rec.JobName, &rec.Trigger, &rec.Status, &rec.StartedAt,
		&rec.FinishedAt, &rec.DurationMs, &code, &reason, &detail); err != nil {
		return rec, err
	}
	rec.StartedAt = rec.StartedAt.UTC()
	if rec.FinishedAt != nil {
		at := rec.FinishedAt.UTC()
		rec.FinishedAt = &at
	}
	rec.HTTPStatus = code
	rec.Error = derefString(reason)
	if detail != nil {
		if err := json.Unmarshal(detail, &rec.Detail); err != nil {
			return rec, fmt.Errorf("job run %d: detail: %w", rec.ID, err)
		}
	}
	return rec, nil
}

func (s *PgRunStore) PruneRuns(ctx context.Context, before time.Time) error {
	if _, err := s.pool.Exec(ctx, `delete from integrations.job_runs
		where started_at < $1 and status <> 'running'`, before.UTC()); err != nil {
		return err
	}
	// A queue can make runs far faster than age removes them.
	_, err := s.pool.Exec(ctx, `delete from integrations.job_runs where id in (
		select id from (
			select id, row_number() over (partition by job_name order by id desc) as place
			from integrations.job_runs where status <> 'running' and job_name like 'queue:%'
		) ranked where place > $1)`, maxQueueRuns)
	return err
}

func (s *PgRunStore) CloseStale(ctx context.Context, startedBefore, now time.Time) error {
	_, err := s.pool.Exec(ctx, `update integrations.job_runs
		set status = $3, finished_at = $2, error = 'the server stopped before this run finished',
			duration_ms = (extract(epoch from ($2::timestamptz - started_at)) * 1000)::bigint
		where status = 'running' and started_at < $1`, startedBefore.UTC(), now.UTC(), OutcomeUnavailable)
	return err
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
