package schedules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/supatype/server/internal/pgdial"
)

// stampedChannel is what pg_topics notifies once it has stamped a topic's rows.
const stampedChannel = "pg_topics_stamped"

// queueMaxConns is the most connections the queue store opens: every statement it makes is short.
const queueMaxConns = 4

// PgQueueStore is the queues schema on the project database.
type PgQueueStore struct {
	pool *pgxpool.Pool
	// receives limits how many connections receiving may use at once.
	receives chan struct{}
}

// reservedConns are kept from receives, for renewals and settles.
const reservedConns = 2

// NewPgQueueStore uses a pool on the server's SQL login.
func NewPgQueueStore(pool *pgxpool.Pool) *PgQueueStore {
	slots := max(1, int(pool.Config().MaxConns)-reservedConns)
	return &PgQueueStore{pool: pool, receives: make(chan struct{}, slots)}
}

// OpenPgQueueStore is the store on a pool of its own on dsn. Opening does not connect, so it can answer
// from the first request, before the run history store is open.
func OpenPgQueueStore(dsn string) (*PgQueueStore, error) {
	cfg, err := pgdial.ParsePoolConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("queues: open the database: %w", err)
	}
	cfg.MaxConns = max(2, min(cfg.MaxConns, queueMaxConns))
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		return nil, fmt.Errorf("queues: open the database: %w", err)
	}
	return NewPgQueueStore(pool), nil
}

// Queues reads queues.config as the login itself: the table has no API grants.
func (s *PgQueueStore) Queues(ctx context.Context) ([]Queue, error) {
	rows, err := s.pool.Query(ctx, `select queue, extract(epoch from visibility)::float8,
		extract(epoch from retention)::float8, handler
		from queues.config where jsonb_typeof(handler) <> 'null' order by queue`)
	if err != nil {
		return nil, noQueuesSchema(err)
	}
	queues, err := pgx.CollectRows(rows, scanQueue)
	return queues, noQueuesSchema(err)
}

// noQueuesSchema drops the error of a database that declares no queue.
func noQueuesSchema(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "3F000") {
		return nil
	}
	return err
}

func scanQueue(row pgx.CollectableRow) (Queue, error) {
	var q Queue
	var seconds float64
	var hold *float64
	var handler []byte
	if err := row.Scan(&q.Name, &seconds, &hold, &handler); err != nil {
		return q, err
	}
	q.Visibility = time.Duration(seconds * float64(time.Second))
	if hold != nil {
		q.Hold = time.Duration(*hold * float64(time.Second))
	}
	// A handler that does not read is not worked, but its function stays closed to outside calls.
	if err := json.Unmarshal(handler, &q.Handler); err != nil {
		q.Unreadable, q.Handler = true, QueueHandler{Function: namedFunction(handler)}
	}
	return q, nil
}

// namedFunction is the function a handler of the wrong shape names, or "".
func namedFunction(handler []byte) string {
	var name string
	if json.Unmarshal(handler, &name) == nil {
		return name
	}
	var fields map[string]any
	if json.Unmarshal(handler, &fields) == nil {
		name, _ = fields["function"].(string)
	}
	return name
}

// asService runs fn in a transaction whose role and claims are the service role's, both local to it.
// The queues.* functions judge the caller by the claims.
func (s *PgQueueStore) asService(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `select set_config('role', 'service_role', true),
			set_config('request.jwt.claims', '{"role":"service_role"}', true)`)
		if err != nil {
			return fmt.Errorf("queues: take the service role: %w", err)
		}
		return fn(tx)
	})
}

// Receive takes up to limit messages, hidden from others for the queue's visibility.
func (s *PgQueueStore) Receive(ctx context.Context, queue, member string, limit int) ([]Message, error) {
	select {
	case s.receives <- struct{}{}:
		defer func() { <-s.receives }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var out []Message
	err := s.asService(ctx, func(tx pgx.Tx) error {
		// A message over the cap is not sent to this server at all: no call could take it.
		rows, err := tx.Query(ctx, `select id, attempt,
			case when octet_length(message::text) <= $4 then message end, sent_at
			from queues.receive($1, $2, $3)`, queue, member, limit, maxBatchBytes)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Message, error) {
			var m Message
			var body []byte
			err := row.Scan(&m.ID, &m.Attempt, &body, &m.SentAt)
			m.Message, m.SentAt, m.Oversize = body, m.SentAt.UTC(), body == nil
			return m, err
		})
		return err
	})
	return out, err
}

// Settle applies the acks and returns those that could not be applied.
func (s *PgQueueStore) Settle(ctx context.Context, queue, member string, acks []Ack) ([]Unsettled, error) {
	encoded, err := json.Marshal(acks)
	if err != nil {
		return nil, fmt.Errorf("queues: encode the acks: %w", err)
	}
	var out []Unsettled
	err = s.asService(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select id, error from queues.settle($1, $2, $3::jsonb)`,
			queue, member, string(encoded))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Unsettled])
		return err
	})
	return out, err
}

// Release gives back what the member holds on the queue.
func (s *PgQueueStore) Release(ctx context.Context, queue, member string) error {
	return s.asService(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `select queues.release($1, $2)`, queue, member)
		return err
	})
}

// Delay has the database read after, which takes more spellings than Go does. A value it cannot
// read is not a delay.
func (s *PgQueueStore) Delay(ctx context.Context, after string, limit time.Duration) (string, bool, error) {
	var seconds *float64
	err := s.pool.QueryRow(ctx, `select case when isfinite(i) and i >= interval '0'
			then least(extract(epoch from i)::float8, nullif($2::float8, 0)) end
		from (select $1::text::interval as i) x`, after, limit.Seconds()).Scan(&seconds)
	if isDataError(err) || (err == nil && seconds == nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return fmt.Sprintf("%f seconds", *seconds), true, nil
}

// PgNotifier listens on a connection of its own, outside every pool.
type PgNotifier struct{ DSN string }

// Listen holds one LISTEN session until it fails or ctx ends.
func (n PgNotifier) Listen(ctx context.Context, connected func(), notified func(string)) error {
	conn, err := pgdial.Connect(ctx, n.DSN)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	if _, err := conn.Exec(ctx, "LISTEN "+stampedChannel); err != nil {
		return err
	}
	connected()
	for {
		notification, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		notified(notification.Payload)
	}
}
