package changelog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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

// room is how much more the queue may hold. Where the change log kept for a slot is limited, as it is on
// a small disk, the queue is held to an eighth of that: storing a save writes as much change log again,
// and every slot reads it.
const room = `select least($1::bigint, case when keep > 0 then keep * 1048576 / 8 end)
		- (select coalesce(sum(stored_bytes), 0)::bigint from ` + hookSavesTable + ` where finished_at is null)
	from (select setting::bigint as keep from pg_settings where name = 'max_slot_wal_keep_size') s`

// thisCluster names the database server the save was made on. Positions in the change log mean nothing
// on another, and a copy of this database made by dump and restore must not send what the original will.
const thisCluster = `(select system_identifier from pg_control_system())`

// storeLimit bounds storing one save.
const storeLimit = 5 * time.Minute

// txQuerier is what the queue needs of a pool: queries, and a transaction to store a save in.
type txQuerier interface {
	querier
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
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
func (p *PGQueue) Lanes(ctx context.Context) ([]laneState, error) {
	var readOnly bool
	if err := p.db.QueryRow(ctx, `select current_setting('transaction_read_only')::bool`).Scan(&readOnly); err != nil {
		return nil, fmt.Errorf("reading which hooks have queued saves: %w", err)
	}
	if readOnly {
		return nil, fmt.Errorf("%w: the database takes no writes", errNoQueue)
	}
	rows, _ := p.db.Query(ctx, `select schema_name, table_name, function_name, bool_or(finished_at is null),
			(max(commit_lsn) - '0/0'::pg_lsn)::bigint,
			(array_agg(kind order by commit_lsn desc, kind desc))[1]
		from `+hookSavesTable+` where cluster = `+thisCluster+` group by 1, 2, 3`)
	lanes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (laneState, error) {
		var l laneState
		return l, row.Scan(&l.schema, &l.table, &l.function, &l.waiting, &l.stored.lsn, &l.stored.kind)
	})
	if missingQueue(err) {
		return nil, fmt.Errorf("%w: %w", errNoQueue, err)
	}
	if err != nil {
		return nil, fmt.Errorf("reading which hooks have queued saves: %w", err)
	}
	return lanes, nil
}

// missingQueue reports an error that says the tables are not there, or not for this login.
func missingQueue(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "42703" || pgErr.Code == "42501")
}

const insertSave = `insert into ` + hookSavesTable + `
	(cluster, save_key, commit_lsn, kind, schema_name, table_name, operation, event, function_name, timeout_ms,
	 on_unavailable, depth, parts)
	values (` + thisCluster + `, $1, $2::text::pg_lsn, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	on conflict (cluster, save_key, function_name) do nothing
	returning id`

// storeSettings are for storing a save. A role's own time limit is sized for API queries. And the change
// log moves on once the save is committed, so the commit has to be on disk by then.
const storeSettings = `select set_config('statement_timeout', '0', true),
	case when current_setting('synchronous_commit') = 'off' then set_config('synchronous_commit', 'local', true) end`

// Put implements QueueStore.
func (p *PGQueue) Put(ctx context.Context, save queuedSave, calls orderedCalls) error {
	ctx, cancel := context.WithTimeout(ctx, storeLimit)
	defer cancel()
	tx, err := p.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storing a large save: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, storeSettings); err != nil {
		return fmt.Errorf("storing a large save: %w", err)
	}
	var id int64
	err = tx.QueryRow(ctx, insertSave, save.key, save.commitLSN, save.kind, save.schema, save.table, save.operation, save.event,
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
		return fmt.Errorf("%w: %w", errUnsure, err)
	}
	return nil
}

// putParts writes a save's calls, or fails with errQueueFull when they do not fit beside what is held.
func (p *PGQueue) putParts(ctx context.Context, tx pgx.Tx, id int64, calls orderedCalls) error {
	rows := &chunkRows{saveID: id, calls: calls}
	if err := tx.QueryRow(ctx, room, p.limit).Scan(&rows.room); err != nil {
		return err
	}
	if rows.room <= 0 {
		return errQueueFull
	}
	columns := []string{"save_id", "part", "chunk", "data"}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"auth", "hook_save_parts"}, columns, rows); err != nil {
		// What the rows failed with is the cause, and Postgres reports it only as text.
		return errors.Join(rows.err, err)
	}
	_, err := tx.Exec(ctx, `update `+hookSavesTable+` set stored_bytes = $2 where id = $1`, id, rows.stored)
	return err
}

// nextCalls is the next call of each save whose turn it is. The save waiting longest always has one. The
// ones behind it join in while they and it are small, in calls and in what they hold. A save and its call
// are read in one statement, so a call another replica has just finished is never seen half gone.
const nextCalls = `with waiting as (
		select * from ` + hookSavesTable + `
		where schema_name = $1 and table_name = $2 and function_name = $3 and finished_at is null
			and cluster = ` + thisCluster + `
		order by id limit $4
	), turn as (
		select *, row_number() over (order by id) as place, max(parts) over (order by id) as widest,
			sum(stored_bytes) over (order by id) as held
		from waiting
	)
	select id, save_key, operation, event, timeout_ms, on_unavailable, depth, next_part, missed,
		(select string_agg(p.data, ''::bytea order by p.chunk) from ` + hookPartsTable + ` p
			where p.save_id = turn.id and p.part = turn.next_part)
	from turn
	where place = 1 or (widest <= $5 and held <= $6)
	order by id`

// sideBySideBytes is the most, as stored, that saves sent side by side may hold between them, since
// their calls are in memory together.
const sideBySideBytes = 256 << 10

// Next implements QueueStore.
func (p *PGQueue) Next(ctx context.Context, l lane) ([]*queuedCall, error) {
	rows, _ := p.db.Query(ctx, nextCalls, l.schema, l.table, l.function, sideBySide, directCalls, sideBySideBytes)
	calls, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*queuedCall, error) {
		c := &queuedCall{Delivery: Delivery{Schema: l.schema, Table: l.table, Function: l.function}}
		var stored []byte
		err := row.Scan(&c.saveID, &c.key, &c.Operation, &c.Event, &c.View.TimeoutMs, &c.View.OnUnavailable, &c.Depth,
			&c.part, &c.missed, &stored)
		if err == nil {
			c.unreadable = unpack(stored, &c.Delivery)
		}
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading the next queued calls: %w", err)
	}
	return calls, nil
}

// finishPart removes a call and moves its save on, in one statement so that neither happens alone.
const finishPart = `with save as (
		select id from ` + hookSavesTable + ` where id = $1 and next_part = $2 and save_key = $4
	), gone as (
		delete from ` + hookPartsTable + ` where save_id in (select id from save) and part = $2
		returning octet_length(data) as size
	)
	update ` + hookSavesTable + ` set next_part = $2 + 1, missed = $3,
		stored_bytes = stored_bytes - (select coalesce(sum(size), 0) from gone),
		finished_at = case when $2 + 1 >= parts then now() end
	where id in (select id from save) and next_part = $2`

// Done implements QueueStore.
func (p *PGQueue) Done(ctx context.Context, c *queuedCall, missed int) error {
	if _, err := p.db.Exec(ctx, finishPart, c.saveID, c.part, missed, c.key); err != nil {
		return fmt.Errorf("recording a sent call: %w", err)
	}
	return nil
}

// Prune implements QueueStore. A day is far longer than a crash sets the change log back.
func (p *PGQueue) Prune(ctx context.Context, lsn string) error {
	_, err := p.db.Exec(ctx, `delete from `+hookSavesTable+`
		where (finished_at < now() - interval '1 day' and commit_lsn <= $1::text::pg_lsn)
			or (cluster <> `+thisCluster+` and created_at < now() - interval '1 day')`, lsn)
	if err != nil {
		return fmt.Errorf("clearing finished saves: %w", err)
	}
	return nil
}

// Backlog implements QueueStore.
func (p *PGQueue) Backlog(ctx context.Context) (Backlog, error) {
	rows, _ := p.db.Query(ctx, `select count(*), coalesce(sum(parts - next_part), 0)::bigint, min(created_at)
		from `+hookSavesTable+` where finished_at is null and cluster = `+thisCluster)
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
