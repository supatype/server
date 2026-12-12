package changelog

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// deadLetterTable is where dead letters live: the auth schema, beside the project's other server
// tables, created by migration 20261212120000.
const deadLetterTable = "auth.hook_dead_letters"

// listColumns are every column but the payload, which a listing leaves out.
const listColumns = `id, delivery_id, function_name, event, schema_name, table_name, operation,
	row_keys, timeout_ms, on_unavailable, depth, payload_bytes, payload_dropped, attempts,
	last_error, first_failed_at, last_failed_at`

// querier is what a pgx pool or connection offers the store.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// PGStore keeps dead letters in Postgres.
type PGStore struct{ db querier }

// NewPGStore builds a store over a pool or connection.
func NewPGStore(db querier) *PGStore { return &PGStore{db: db} }

const saveSQL = `insert into ` + deadLetterTable + `
	(delivery_id, function_name, event, schema_name, table_name, operation, row_keys, timeout_ms,
	 on_unavailable, depth, payload, payload_bytes, payload_dropped, attempts, last_error)
	values ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10, $11::jsonb, $12, $13, $14, $15)
	on conflict (delivery_id, function_name) do update set
		attempts = ` + deadLetterTable + `.attempts + excluded.attempts,
		last_error = excluded.last_error,
		last_failed_at = now()`

// Save implements DeadLetterStore.
func (s *PGStore) Save(ctx context.Context, d DeadLetter) error {
	keys := string(d.RowKeys)
	if keys == "" || keys == "null" {
		keys = "[]"
	}
	var payload any
	if d.Payload != nil {
		payload = string(d.Payload)
	}
	_, err := s.db.Exec(ctx, saveSQL, d.DeliveryID, d.Function, d.Event, d.Schema, d.Table, d.Operation,
		keys, d.TimeoutMs, d.OnUnavailable, d.Depth, payload, d.PayloadBytes, d.PayloadDropped,
		d.Attempts, d.LastError)
	if err != nil {
		return fmt.Errorf("saving the dead letter: %w", err)
	}
	return nil
}

// List implements DeadLetterStore.
func (s *PGStore) List(ctx context.Context, f ListFilter) ([]DeadLetter, error) {
	f = f.bounded()
	rows, err := s.db.Query(ctx, `select `+listColumns+` from `+deadLetterTable+`
		where id > $1 and ($2 = '' or function_name = $2) and ($3 = '' or table_name = $3)
		order by id limit $4`, f.After, f.Function, f.Table, f.Limit)
	if err != nil {
		return nil, fmt.Errorf("listing dead letters: %w", err)
	}
	return collect(rows, false)
}

// Select implements DeadLetterStore.
func (s *PGStore) Select(ctx context.Context, sel Selector, limit int) ([]DeadLetter, error) {
	rows, err := s.db.Query(ctx, `select `+listColumns+`, payload from `+deadLetterTable+`
		where (cardinality($1::bigint[]) = 0 or id = any($1)) and ($2 = '' or function_name = $2)
		order by id limit $3`, nonNil(sel.IDs), sel.Function, limit)
	if err != nil {
		return nil, fmt.Errorf("selecting dead letters: %w", err)
	}
	return collect(rows, true)
}

// nonNil keeps a nil slice from reaching Postgres as a null array.
func nonNil(ids []int64) []int64 {
	if ids == nil {
		return []int64{}
	}
	return ids
}

// collect reads every row and closes them.
func collect(rows pgx.Rows, withPayload bool) ([]DeadLetter, error) {
	defer rows.Close()
	var out []DeadLetter
	for rows.Next() {
		var d DeadLetter
		dest := []any{&d.ID, &d.DeliveryID, &d.Function, &d.Event, &d.Schema, &d.Table, &d.Operation,
			&d.RowKeys, &d.TimeoutMs, &d.OnUnavailable, &d.Depth, &d.PayloadBytes, &d.PayloadDropped,
			&d.Attempts, &d.LastError, &d.FirstFailedAt, &d.LastFailedAt}
		if withPayload {
			dest = append(dest, &d.Payload)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("reading a dead letter: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading dead letters: %w", err)
	}
	return out, nil
}

// RecordFailure implements DeadLetterStore.
func (s *PGStore) RecordFailure(ctx context.Context, id int64, reason string) error {
	_, err := s.db.Exec(ctx, `update `+deadLetterTable+`
		set attempts = attempts + 1, last_error = $2, last_failed_at = now() where id = $1`,
		id, clip(reason, maxStoredError))
	if err != nil {
		return fmt.Errorf("counting the failed replay: %w", err)
	}
	return nil
}

// Delete implements DeadLetterStore.
func (s *PGStore) Delete(ctx context.Context, sel Selector) (int64, error) {
	if err := sel.Validate(); err != nil {
		return 0, err
	}
	tag, err := s.db.Exec(ctx, `delete from `+deadLetterTable+`
		where (cardinality($1::bigint[]) = 0 or id = any($1)) and ($2 = '' or function_name = $2)`,
		nonNil(sel.IDs), sel.Function)
	if err != nil {
		return 0, fmt.Errorf("deleting dead letters: %w", err)
	}
	return tag.RowsAffected(), nil
}
