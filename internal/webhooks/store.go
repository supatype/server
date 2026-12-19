package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/serverdb"
)

// Store keeps webhook deliveries and attempts in the integrations schema.
type Store struct {
	pool *pgxpool.Pool
}

// OpenStore opens the project database and applies the integrations migrations.
func OpenStore(ctx context.Context, dsn string) (*Store, error) {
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
		return nil, fmt.Errorf("webhooks: %w", err)
	}
	return &Store{pool: st.Pool()}, nil
}

// NewStore wraps a pool whose database already has the migrations applied.
func NewStore(p *pgxpool.Pool) *Store { return &Store{pool: p} }

const deliveryColumns = `id::text, seq, event_id, webhook_name, model, table_name, event, status,
	payload, attempts, cycle_attempts, occurred_at, created_at, next_attempt_at, last_attempt_at,
	finished_at, response_status, last_error`

func scanDelivery(r pgx.Row) (*Delivery, error) {
	var d Delivery
	var errText *string
	err := r.Scan(&d.ID, &d.Seq, &d.EventID, &d.Webhook, &d.Model, &d.Table, &d.Event, &d.Status,
		&d.Payload, &d.Attempts, &d.CycleAttempts, &d.OccurredAt, &d.CreatedAt, &d.NextAttemptAt,
		&d.LastAttemptAt, &d.FinishedAt, &d.ResponseStatus, &errText)
	if err != nil {
		return nil, err
	}
	d.OccurredAt, d.CreatedAt = d.OccurredAt.UTC(), d.CreatedAt.UTC()
	d.NextAttemptAt, d.LastAttemptAt, d.FinishedAt = utcPtr(d.NextAttemptAt), utcPtr(d.LastAttemptAt), utcPtr(d.FinishedAt)
	if errText != nil {
		d.Error = *errText
	}
	d.AttemptLog = []Attempt{}
	return &d, nil
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// Insert adds a batch of deliveries in one transaction. A transaction folded twice after a crash
// has the same event_id, which is skipped, so at-least-once enqueue stays idempotent.
func (s *Store) Insert(ctx context.Context, seeds []DeliverySeed) error {
	if len(seeds) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, d := range seeds {
		if _, err := tx.Exec(ctx, `insert into integrations.webhook_deliveries
			(id, event_id, webhook_name, model, table_name, event, payload, occurred_at, next_attempt_at)
			values ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $8)
			on conflict (event_id) do nothing`,
			d.ID, d.EventID, d.Webhook, d.Model, d.Table, d.Event, d.Payload, d.OccurredAt.UTC()); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// Due returns deliveries ready for an attempt, oldest first.
func (s *Store) Due(ctx context.Context, now time.Time, limit int) ([]Delivery, error) {
	rows, err := s.pool.Query(ctx, `select `+deliveryColumns+`
		from integrations.webhook_deliveries
		where status = 'sending'
		   or (status in ('pending', 'retrying') and (next_attempt_at is null or next_attempt_at <= $1))
		order by created_at, id limit $2`, now.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Delivery{}
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// Claim moves a delivery into sending and counts the attempt. It returns the totals after counting.
func (s *Store) Claim(ctx context.Context, id string, now time.Time) (attempts, cycle int, err error) {
	err = s.pool.QueryRow(ctx, `update integrations.webhook_deliveries
		set status = 'sending', attempts = attempts + 1, cycle_attempts = cycle_attempts + 1,
			next_attempt_at = null, last_attempt_at = $2
		where id = $1::uuid and status in ('pending', 'retrying', 'sending')
		returning attempts, cycle_attempts`, id, now.UTC()).Scan(&attempts, &cycle)
	return attempts, cycle, err
}

// FinishAttempt records one attempt and moves the delivery to delivered, retrying or failed.
// attemptStatus is "delivered", "retry" or "failed"; next is set for a retry.
func (s *Store) FinishAttempt(ctx context.Context, id string, attemptNumber int, attemptStatus string, res outbound.Result, started, finished time.Time, durationMs int64, next *time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var code *int
	if res.Status != 0 {
		v := res.Status
		code = &v
	}
	var errText *string
	if res.Reason != "" {
		v := res.Reason
		errText = &v
	}
	if _, err := tx.Exec(ctx, `insert into integrations.webhook_delivery_attempts
		(delivery_id, attempt_number, status, started_at, finished_at, duration_ms, response_status, error)
		values ($1::uuid, $2, $3, $4, $5, $6, $7, $8)`,
		id, attemptNumber, attemptStatus, started.UTC(), finished.UTC(), durationMs, code, errText); err != nil {
		return err
	}
	var updateErr error
	switch attemptStatus {
	case "delivered":
		_, updateErr = tx.Exec(ctx, `update integrations.webhook_deliveries
			set status = 'delivered', finished_at = $2, response_status = $3, last_error = null,
				next_attempt_at = null where id = $1::uuid`,
			id, finished.UTC(), code)
	case "retry":
		_, updateErr = tx.Exec(ctx, `update integrations.webhook_deliveries
			set status = 'retrying', next_attempt_at = $2, response_status = $3, last_error = $4,
				finished_at = null where id = $1::uuid`,
			id, next, code, errText)
	default:
		_, updateErr = tx.Exec(ctx, `update integrations.webhook_deliveries
			set status = 'failed', finished_at = $2, response_status = $3, last_error = $4,
				next_attempt_at = null where id = $1::uuid`,
			id, finished.UTC(), code, errText)
	}
	if updateErr != nil {
		return updateErr
	}
	return tx.Commit(ctx)
}

// Resend starts a fresh automatic cycle for an existing delivery, keeping its id, payload and
// total attempt count.
func (s *Store) Resend(ctx context.Context, webhookName, id string, now time.Time) (*Delivery, error) {
	d, err := scanDelivery(s.pool.QueryRow(ctx, `update integrations.webhook_deliveries
		set status = 'pending', cycle_attempts = 0, next_attempt_at = $3, finished_at = null,
			last_error = null
		where id = $1::uuid and webhook_name = $2
		returning `+deliveryColumns, id, webhookName, now.UTC()))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	attempts, err := s.attemptsFor(ctx, []string{d.ID})
	if err != nil {
		return nil, err
	}
	d.AttemptLog = attempts[d.ID]
	if d.AttemptLog == nil {
		d.AttemptLog = []Attempt{}
	}
	return d, nil
}

// ListDeliveries returns one page for a webhook, newest first. before is the seq of the last row
// on the previous page.
func (s *Store) ListDeliveries(ctx context.Context, webhookName string, limit int, before int64) ([]Delivery, error) {
	rows, err := s.pool.Query(ctx, `select `+deliveryColumns+`
		from integrations.webhook_deliveries
		where webhook_name = $1 and ($2::bigint = 0 or seq < $2)
		order by seq desc limit $3`, webhookName, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Delivery{}
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	ids := make([]string, len(out))
	for i := range out {
		ids[i] = out[i].ID
	}
	attempts, err := s.attemptsFor(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].AttemptLog = attempts[out[i].ID]
		if out[i].AttemptLog == nil {
			out[i].AttemptLog = []Attempt{}
		}
	}
	return out, nil
}

func (s *Store) attemptsFor(ctx context.Context, ids []string) (map[string][]Attempt, error) {
	rows, err := s.pool.Query(ctx, `select id, delivery_id::text, attempt_number, status,
		started_at, finished_at, duration_ms, response_status, error
		from integrations.webhook_delivery_attempts
		where delivery_id::text = any($1::text[])
		order by id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]Attempt{}
	for rows.Next() {
		var a Attempt
		var deliveryID string
		var errText *string
		if err := rows.Scan(&a.ID, &deliveryID, &a.AttemptNumber, &a.Status, &a.StartedAt, &a.FinishedAt,
			&a.DurationMs, &a.ResponseStatus, &errText); err != nil {
			return nil, err
		}
		a.StartedAt, a.FinishedAt = a.StartedAt.UTC(), a.FinishedAt.UTC()
		if errText != nil {
			a.Error = *errText
		}
		out[deliveryID] = append(out[deliveryID], a)
	}
	return out, rows.Err()
}

// Prune deletes finished deliveries older than before, cascading to their attempts. In-flight
// deliveries are never removed.
func (s *Store) Prune(ctx context.Context, before time.Time) error {
	_, err := s.pool.Exec(ctx, `delete from integrations.webhook_deliveries
		where status in ('delivered', 'failed') and created_at < $1`, before.UTC())
	return err
}

// Close releases the pool.
func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// Payload helpers keep the stored JSON shape stable for receivers and Studio.
func encodePayload(fields map[string]any) (json.RawMessage, error) {
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(body), nil
}
