package emailoutbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// store reads and writes the queue. Its tables are the email schema's, whose migrations
// internal/emaildesigns applies.
type store struct{ pool *pgxpool.Pool }

const columns = `id::text, seq, email, model, table_name, event, record, recipient, status, subject,
	design_version, attempts, occurred_at, next_attempt_at, sent_at, finished_at, reason,
	details, approved, cycle, cycle_attempts`

func scan(r pgx.Row, more ...any) (Email, error) {
	var e Email
	var details []byte
	err := r.Scan(append([]any{&e.ID, &e.Seq, &e.Name, &e.Model, &e.Table, &e.Event, &e.Record, &e.Recipient,
		&e.Status, &e.Subject, &e.DesignVersion, &e.Attempts, &e.OccurredAt, &e.NextAttemptAt, &e.SentAt,
		&e.FinishedAt, &e.Reason, &details, &e.approved, &e.cycle, &e.cycleAttempts}, more...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Email{}, ErrNotFound
	}
	if err == nil {
		err = json.Unmarshal(details, &e.details)
	}
	if err != nil {
		return Email{}, fmt.Errorf("emailoutbox: read an email: %w", err)
	}
	e.OccurredAt = e.OccurredAt.UTC()
	for _, at := range []*time.Time{e.NextAttemptAt, e.SentAt, e.FinishedAt} {
		if at != nil {
			*at = at.UTC()
		}
	}
	return e, nil
}

// list reads emails without what was written in them, which can be large.
func (s store) list(ctx context.Context, sql string, args ...any) ([]Email, error) {
	rows, err := s.pool.Query(ctx, "select "+columns+" from email.deliveries "+sql, args...)
	if err != nil {
		return nil, fmt.Errorf("emailoutbox: list: %w", err)
	}
	defer rows.Close()
	out := []Email{}
	for rows.Next() {
		e, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// insert queues a batch in one transaction. A change read again after a crash has the same event id
// and is skipped.
func (s store) insert(ctx context.Context, seeds []seed, now time.Time) error {
	queue := &pgx.Batch{}
	for _, d := range seeds {
		queue.Queue(`insert into email.deliveries
			(id, event_id, email, model, table_name, event, record, details, recipient, occurred_at, created_at)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10) on conflict (event_id) do nothing`,
			d.id, d.eventID, d.name, d.model, d.table, d.event, d.record, d.details, d.recipient, now)
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return tx.SendBatch(ctx, queue).Close() })
	if err != nil {
		return fmt.Errorf("emailoutbox: queue: %w", err)
	}
	return nil
}

// due is the emails ready for an attempt, oldest first. While the hour is full, the waiting ones are
// not. One left at sending belongs to a server that stopped, because only the leader sends and it
// finishes one before the next.
func (s store) due(ctx context.Context, now time.Time, limit int, full bool) ([]Email, error) {
	// Written out, so that each form can use its own index.
	statuses := `('pending', 'sending', 'retrying', 'waiting')`
	if full {
		statuses = `('pending', 'sending', 'retrying')`
	}
	return s.list(ctx, `where status in `+statuses+`
		and (next_attempt_at is null or next_attempt_at <= $1) order by seq limit $2`, now, limit)
}

// wait marks every new email as waiting for the hour to free up.
func (s store) wait(ctx context.Context, reason string) error {
	_, err := s.pool.Exec(ctx, `update email.deliveries set status = 'waiting', reason = $1
		where status = 'pending' and not approved`, reason)
	if err != nil {
		return fmt.Errorf("emailoutbox: wait: %w", err)
	}
	return nil
}

// claim counts an attempt and marks the email as being sent.
func (s store) claim(ctx context.Context, e *Email, now time.Time) error {
	err := s.pool.QueryRow(ctx, `update email.deliveries set status = 'sending', attempts = attempts + 1,
			cycle_attempts = cycle_attempts + 1, next_attempt_at = null, last_attempt_at = $2
		where id = $1 and status in ('pending', 'sending', 'retrying', 'waiting')
		returning attempts, cycle_attempts`, e.ID, now).Scan(&e.Attempts, &e.cycleAttempts)
	if err != nil {
		return fmt.Errorf("emailoutbox: claim: %w", err)
	}
	return nil
}

// keep saves what was drawn, so every attempt of a cycle sends the same email. Resend refuses an
// idempotency key that comes back with other content.
func (s store) keep(ctx context.Context, e *Email) error {
	_, err := s.pool.Exec(ctx, `update email.deliveries
		set recipient = $2, design_version = $3, subject = $4, html = $5, plain = $6 where id = $1`,
		e.ID, e.Recipient, e.DesignVersion, e.Subject, e.html, e.plain)
	if err != nil {
		return fmt.Errorf("emailoutbox: keep the drawn email: %w", err)
	}
	return nil
}

// written reads back what keep saved.
func (s store) written(ctx context.Context, e *Email) error {
	err := s.pool.QueryRow(ctx, "select html, plain from email.deliveries where id = $1", e.ID).Scan(&e.html, &e.plain)
	if err != nil {
		return fmt.Errorf("emailoutbox: read the drawn email: %w", err)
	}
	return nil
}

// ending is how an email leaves a pass.
type ending struct {
	status     string
	reason     string
	providerID string
	next       *time.Time
	started    time.Time
	finished   time.Time
}

// outcomes is how an attempt ended, for the statuses an attempt ends in. An email that was held or
// recorded was not tried.
var outcomes = map[string]string{StatusSent: "sent", StatusRetrying: "retry", StatusFailed: "failed"}

// finish writes how an email left a pass, and says so on e.
func (s store) finish(ctx context.Context, e *Email, end ending) error {
	e.Status = end.status
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `update email.deliveries set status = $2, reason = nullif($3, ''),
				provider_id = coalesce(nullif($4, ''), provider_id), next_attempt_at = $5,
				sent_at = case when $2 = 'sent' then $6 else sent_at end,
				finished_at = case when $2 = 'retrying' then null else $6 end
			where id = $1`, e.ID, end.status, end.reason, end.providerID, end.next, end.finished); err != nil {
			return fmt.Errorf("emailoutbox: finish: %w", err)
		}
		outcome, attempted := outcomes[end.status]
		if !attempted {
			return nil
		}
		if _, err := tx.Exec(ctx, `insert into email.delivery_attempts
			(delivery_id, attempt, outcome, started_at, finished_at, reason) values ($1, $2, $3, $4, $5, nullif($6, ''))`,
			e.ID, e.Attempts, outcome, end.started, end.finished, end.reason); err != nil {
			return fmt.Errorf("emailoutbox: record the attempt: %w", err)
		}
		return nil
	})
}

// nthNewestSent is when the nth newest email since then was sent, or nil when fewer were.
func (s store) nthNewestSent(ctx context.Context, since time.Time, n int) (*time.Time, error) {
	var at time.Time
	err := s.pool.QueryRow(ctx, `select sent_at from email.deliveries where sent_at > $1
		order by sent_at desc offset $2 limit 1`, since, n-1).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("emailoutbox: read the hour: %w", err)
	}
	at = at.UTC()
	return &at, nil
}

// waiting counts the emails that wait for room.
func (s store) waiting(ctx context.Context) (int, error) {
	return s.count(ctx, "status = 'waiting'")
}

// sentSince counts what the project sent after since.
func (s store) sentSince(ctx context.Context, since time.Time) (int, error) {
	return s.count(ctx, "sent_at > $1", since)
}

// sentTo counts one email sent to one address after since.
func (s store) sentTo(ctx context.Context, since time.Time, name, recipient string) (int, error) {
	return s.count(ctx, "sent_at > $1 and email = $2 and lower(recipient) = lower($3)", since, name, recipient)
}

func (s store) count(ctx context.Context, where string, args ...any) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx, "select count(*) from email.deliveries where "+where, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("emailoutbox: count: %w", err)
	}
	return n, nil
}

// again starts a new cycle for a finished email because a person asked. It is drawn anew, so a design
// fixed since is used.
func (s store) again(ctx context.Context, id string) (Email, error) {
	e, err := scan(s.pool.QueryRow(ctx, `update email.deliveries set status = 'pending', approved = true,
			cycle = cycle + 1, cycle_attempts = 0, next_attempt_at = null, finished_at = null, reason = null,
			design_version = null, subject = null, html = null, plain = null
		where id = $1 and status not in ('pending', 'sending', 'retrying') returning `+columns, id))
	if !errors.Is(err, ErrNotFound) {
		return e, err
	}
	if _, err := s.one(ctx, id); err != nil {
		return Email{}, err
	}
	return Email{}, ErrOnItsWay
}

func (s store) one(ctx context.Context, id string) (Detail, error) {
	var d Detail
	var err error
	d.Email, err = scan(s.pool.QueryRow(ctx, "select "+columns+", provider_id, html, plain from email.deliveries where id = $1", id), &d.ProviderID, &d.HTML, &d.Text)
	if err != nil {
		return Detail{}, err
	}
	rows, err := s.pool.Query(ctx, `select attempt, outcome, started_at, finished_at, reason
		from email.delivery_attempts where delivery_id = $1 order by id`, id)
	if err != nil {
		return Detail{}, fmt.Errorf("emailoutbox: attempts: %w", err)
	}
	d.AttemptLog, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Attempt, error) {
		var a Attempt
		err := r.Scan(&a.Attempt, &a.Outcome, &a.StartedAt, &a.FinishedAt, &a.Reason)
		a.StartedAt, a.FinishedAt = a.StartedAt.UTC(), a.FinishedAt.UTC()
		return a, err
	})
	if err != nil {
		return Detail{}, fmt.Errorf("emailoutbox: attempts: %w", err)
	}
	return d, nil
}

// page is one page of history, newest first. before is the seq of the last email of the page before.
func (s store) page(ctx context.Context, f Filter) ([]Email, error) {
	return s.list(ctx, `where ($1 = '' or email = $1) and ($2 = '' or status = $2)
		and ($3::bigint = 0 or seq < $3) order by seq desc limit $4`, f.Name, f.Status, f.Before, f.Limit)
}

// prune deletes finished emails older than before.
func (s store) prune(ctx context.Context, before time.Time) error {
	_, err := s.pool.Exec(ctx, `delete from email.deliveries
		where status in ('sent', 'failed', 'held', 'recorded') and created_at < $1`, before)
	if err != nil {
		return fmt.Errorf("emailoutbox: prune: %w", err)
	}
	return nil
}
