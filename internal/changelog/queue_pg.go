package changelog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Where queued saves live: the auth schema, beside the dead letters, created by migration
// 20270101200000.
const (
	hookSavesTable = "auth.hook_saves"
	hookPartsTable = "auth.hook_save_parts"
)

// maxQueued is the most the queue holds, as stored. It shares the disk with the project's own data, and
// a full disk would stop every write rather than delay some hooks.
const maxQueued = 128 << 20

// storeLimit bounds storing one save.
const storeLimit = 5 * time.Minute

// txQuerier is what the queue needs of a pool: queries, and a transaction to store a save in.
type txQuerier interface {
	querier
	Begin(ctx context.Context) (pgx.Tx, error)
}

// PGQueue keeps queued saves in Postgres.
type PGQueue struct {
	db txQuerier
	// limit is maxQueued. A test lowers it.
	limit int64
}

// NewPGQueue builds a queue over a pool.
func NewPGQueue(db txQuerier) *PGQueue { return &PGQueue{db: db, limit: maxQueued} }

// Lanes implements QueueStore.
func (p *PGQueue) Lanes(ctx context.Context) ([]lane, error) {
	rows, _ := p.db.Query(ctx, `select distinct schema_name, table_name, function_name
		from `+hookSavesTable+` where finished_at is null`)
	lanes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (lane, error) {
		var l lane
		return l, row.Scan(&l.schema, &l.table, &l.function)
	})
	if err != nil {
		return nil, fmt.Errorf("reading which hooks have queued saves: %w", err)
	}
	return lanes, nil
}

const insertSave = `insert into ` + hookSavesTable + `
	(save_key, commit_lsn, schema_name, table_name, operation, event, function_name, timeout_ms,
	 on_unavailable, depth, parts)
	values ($1, $2::text::pg_lsn, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	on conflict (save_key, function_name) do nothing
	returning id`

// Put implements QueueStore.
func (p *PGQueue) Put(ctx context.Context, save queuedSave, calls orderedCalls) error {
	ctx, cancel := context.WithTimeout(ctx, storeLimit)
	defer cancel()
	tx, err := p.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storing a large save: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// A role's own limit is sized for API queries, and a large save can take longer to write.
	if _, err := tx.Exec(ctx, `set local statement_timeout = 0`); err != nil {
		return fmt.Errorf("storing a large save: %w", err)
	}
	var id int64
	err = tx.QueryRow(ctx, insertSave, save.key, save.commitLSN, save.schema, save.table, save.operation, save.event,
		save.function, save.view.TimeoutMs, save.view.OnUnavailable, save.depth, calls.count()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		// Stored by an earlier read of the same changes, and perhaps sent since.
		return nil
	}
	if err != nil {
		return fmt.Errorf("storing a large save: %w", err)
	}
	if err := p.putParts(ctx, tx, id, calls); err != nil {
		return fmt.Errorf("storing the calls of a large save: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("storing a large save: %w", err)
	}
	return nil
}

// putParts writes a save's calls, or fails with errQueueFull when they do not fit beside what is held.
func (p *PGQueue) putParts(ctx context.Context, tx pgx.Tx, id int64, calls orderedCalls) error {
	var held int64
	if err := tx.QueryRow(ctx, `select coalesce(sum(stored_bytes), 0)::bigint from `+hookSavesTable+`
		where finished_at is null`).Scan(&held); err != nil {
		return err
	}
	rows := &chunkRows{saveID: id, calls: calls, room: p.limit - held}
	columns := []string{"save_id", "part", "chunk", "data"}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"auth", "hook_save_parts"}, columns, rows); err != nil {
		// What the rows failed with is the cause, and Postgres reports it only as text.
		return errors.Join(rows.err, err)
	}
	_, err := tx.Exec(ctx, `update `+hookSavesTable+` set stored_bytes = $2 where id = $1`, id, rows.stored)
	return err
}

const nextSave = `select id, operation, event, timeout_ms, on_unavailable, depth, next_part, missed
	from ` + hookSavesTable + `
	where schema_name = $1 and table_name = $2 and function_name = $3 and finished_at is null
	order by id limit 1`

// Next implements QueueStore.
func (p *PGQueue) Next(ctx context.Context, l lane) (*queuedCall, error) {
	c := &queuedCall{Delivery: Delivery{Schema: l.schema, Table: l.table, Function: l.function}}
	rows, _ := p.db.Query(ctx, nextSave, l.schema, l.table, l.function)
	_, err := pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (struct{}, error) {
		return struct{}{}, row.Scan(&c.saveID, &c.Operation, &c.Event, &c.View.TimeoutMs, &c.View.OnUnavailable, &c.Depth, &c.part, &c.missed)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the next queued save: %w", err)
	}
	stored, err := p.part(ctx, c.saveID, c.part)
	if err != nil {
		return nil, err
	}
	c.unreadable = unpack(stored, &c.Delivery)
	return c, nil
}

// part is one call as it was packed.
func (p *PGQueue) part(ctx context.Context, saveID int64, part int) ([]byte, error) {
	rows, _ := p.db.Query(ctx, `select data from `+hookPartsTable+` where save_id = $1 and part = $2 order by chunk`, saveID, part)
	chunks, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return nil, fmt.Errorf("reading a queued call: %w", err)
	}
	return bytes.Join(chunks, nil), nil
}

// finishPart removes a call and moves its save on, in one statement so that neither happens alone.
const finishPart = `with gone as (delete from ` + hookPartsTable + ` where save_id = $1 and part = $2)
	update ` + hookSavesTable + ` set next_part = $2 + 1, missed = $3,
		finished_at = case when $2 + 1 >= parts then now() end
	where id = $1 and next_part = $2`

// Done implements QueueStore.
func (p *PGQueue) Done(ctx context.Context, c *queuedCall, missed int) error {
	if _, err := p.db.Exec(ctx, finishPart, c.saveID, c.part, missed); err != nil {
		return fmt.Errorf("recording a sent call: %w", err)
	}
	return nil
}

// Prune implements QueueStore. A day is far longer than a crash sets the change log back.
func (p *PGQueue) Prune(ctx context.Context, lsn string) error {
	_, err := p.db.Exec(ctx, `delete from `+hookSavesTable+`
		where finished_at < now() - interval '1 day' and commit_lsn <= $1::text::pg_lsn`, lsn)
	if err != nil {
		return fmt.Errorf("clearing finished saves: %w", err)
	}
	return nil
}

// Backlog implements QueueStore.
func (p *PGQueue) Backlog(ctx context.Context) (Backlog, error) {
	rows, _ := p.db.Query(ctx, `select count(*), coalesce(sum(parts - next_part), 0)::bigint, min(created_at)
		from `+hookSavesTable+` where finished_at is null`)
	return pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (Backlog, error) {
		var b Backlog
		var oldest *time.Time
		if err := row.Scan(&b.Saves, &b.Calls, &oldest); err != nil {
			return b, err
		}
		if oldest != nil {
			b.Oldest = *oldest
		}
		return b, nil
	})
}
