package txwrite

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// maxTxTime is the most one write transaction may run, whatever is left of the call's budget.
const maxTxTime = 6 * time.Second

// Run executes the plan as one transaction: all of it or none of it. Nothing in it knows about bulk
// upserts or nesting; both are plans.
//
// The order is the design's section 3.2. Validators and before hooks of the steps that need nothing
// from an earlier step run first, with no transaction open and no lock held (the REST path's order).
// Then BEGIN, the settings PostgREST would have set, the plan's Guard, and the steps in order. A step
// with From fills those fields from the rows already written, runs its own validators and hooks, and
// writes. COMMIT is sent once nothing has been cancelled, and after hooks fire from the change log or,
// where the request path owns them, here.
//
// The whole call is bound by Budget.Total.
func (e *Executor) Run(ctx context.Context, id Identity, plan Plan) ([]Written, error) {
	if err := e.Available(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, e.cfg.Budget.Total)
	defer cancel()
	return e.run(ctx, id, plan, nil)
}

// run is Run under a budget the caller has already set. own names the unique indexes that back the
// plan's upsert key, so a violation of one is a plain conflict.
func (e *Executor) run(ctx context.Context, id Identity, plan Plan, own map[string]bool) ([]Written, error) {
	if err := plan.validate(); err != nil {
		return nil, err
	}
	works := e.newWork(ctx, id, plan)
	if err := e.refuseTooDeep(ctx, id, works); err != nil {
		return nil, err
	}
	if err := e.hooksBeforeTransaction(ctx, id, works); err != nil {
		return nil, err
	}
	if id.AfterPath == "" {
		id.AfterPath = e.afterMark(ctx, id, works)
	}
	rows, err := e.transact(ctx, id, plan, works, own)
	if err != nil {
		return nil, err
	}
	e.fireAfter(ctx, id, works, rows)
	return flatten(works, rows), nil
}

// hooksBeforeTransaction runs every validator and then every before hook of the steps that need
// nothing from an earlier one, under Budget.Hooks. Validators of all rows come first, so one failing
// on record 37 means no before hook was called at all.
func (e *Executor) hooksBeforeTransaction(ctx context.Context, id Identity, works []stepWork) error {
	ready := func(i int) bool { return !works[i].step.hasFrom() }
	hctx, cancel := context.WithTimeout(ctx, e.cfg.Budget.Hooks)
	defer cancel()
	if err := e.validateRows(hctx, id, works, ready); err != nil {
		return err
	}
	if err := e.beforeHooks(hctx, id, works, ready); err != nil {
		return err
	}
	if hctx.Err() != nil {
		return errTimeout() // a hook that was let through unanswered must not outlive the budget
	}
	return nil
}

// transact is the transaction: begin, guard, the steps, commit.
func (e *Executor) transact(ctx context.Context, id Identity, plan Plan, works []stepWork, own map[string]bool) ([][]writtenRow, error) {
	first := plan.Steps[0]
	tx, err := e.Begin(ctx, id, BeginOptions{Method: httpMethod(first.Op), Path: first.Table.path()})
	if err != nil {
		return nil, e.mapErr(err, "", own)
	}
	defer tx.Close()

	tctx, cancel := context.WithTimeout(ctx, maxTxTime)
	defer cancel()
	if plan.Guard != nil {
		if err := plan.Guard(tctx, tx.Pgx()); err != nil {
			return nil, e.mapErr(err, "", own)
		}
	}
	written, err := e.writeSteps(tctx, tx, id, plan, works, own)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(tctx); err != nil {
		return nil, e.mapErr(err, "", own)
	}
	return written, nil
}

func (e *Executor) writeSteps(ctx context.Context, tx *Tx, id Identity, plan Plan, works []stepWork, own map[string]bool) ([][]writtenRow, error) {
	need := refColumns(plan)
	written := make([][]writtenRow, len(works))
	for i := range works {
		w := &works[i]
		if w.step.hasFrom() {
			if err := e.hooksInTransaction(ctx, id, works, i, written); err != nil {
				return nil, err
			}
		}
		rows, err := e.writeStep(ctx, tx, w, e.firesHere(ctx, id, *w), need[i], own)
		if err != nil {
			return nil, err
		}
		written[i] = rows
	}
	return written, nil
}

// hooksInTransaction fills a step's From fields from the rows already written and runs the step's
// validators and hooks now, under what is left of the transaction's time.
func (e *Executor) hooksInTransaction(ctx context.Context, id Identity, works []stepWork, i int, written [][]writtenRow) error {
	w := &works[i]
	for r, row := range w.rows {
		fields := maps.Clone(row.Fields)
		if fields == nil {
			fields = map[string]json.RawMessage{}
		}
		for col, ref := range row.From {
			value, ok := written[ref.Step][ref.Row].extras[extraRef+ref.Column]
			if !ok {
				return &Error{Status: http.StatusInternalServerError, Code: CodeInternal, Key: row.Key}
			}
			fields[col] = value
		}
		w.rows[r].Fields = fields
	}
	only := func(n int) bool { return n == i }
	if err := e.validateRows(ctx, id, works, only); err != nil {
		return err
	}
	return e.beforeHooks(ctx, id, works, only)
}

// refColumns is, per step, the columns later steps take values from, which that step reads back.
func refColumns(plan Plan) map[int][]string {
	out := map[int][]string{}
	for _, s := range plan.Steps {
		for _, r := range s.Rows {
			for _, ref := range r.From {
				if !slices.Contains(out[ref.Step], ref.Column) {
					out[ref.Step] = append(out[ref.Step], ref.Column)
				}
			}
		}
	}
	return out
}

// writeStep writes the step's rows, one statement each, so the row at fault is known.
func (e *Executor) writeStep(ctx context.Context, tx *Tx, w *stepWork, withKey bool, refs []string, own map[string]bool) ([]writtenRow, error) {
	if err := tx.SetWrite(ctx, httpMethod(w.step.Op), w.step.Table.path()); err != nil {
		return nil, e.mapErr(err, "", own)
	}
	returning := returningList(w.step.Table, withKey, refs)
	out := make([]writtenRow, len(w.rows))
	for i, row := range w.rows {
		text, err := e.writeRow(ctx, tx, w.step, row, returning)
		if err != nil {
			return nil, e.mapErr(err, row.Key, own)
		}
		if out[i], err = splitExtras(text); err != nil {
			return nil, e.mapErr(err, row.Key, own)
		}
	}
	return out, nil
}

// writeRow runs one row's statement and returns the row it gave back as jsonb text. An update that
// matched nothing is a row the caller cannot change: the rows it can see were found by the lock.
func (e *Executor) writeRow(ctx context.Context, tx *Tx, s Step, row Row, returning string) (string, error) {
	payload, err := json.Marshal(row.Fields)
	if err != nil {
		return "", err
	}
	cols := columnNames(row.Fields)
	var sql string
	args := []any{string(payload)}
	if s.Op == OpInsert {
		sql = insertSQL(s.Table, cols, returning)
	} else {
		var more []any
		sql, more = updateSQL(s.Table, cols, row.Match, returning)
		args = append(args, more...)
	}
	var text string
	err = tx.Pgx().QueryRow(ctx, sql, args...).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", &Error{Status: http.StatusForbidden, Code: CodeForbidden, Key: row.Key}
	}
	return text, err
}

// splitExtras separates the record from the columns read beside it.
func splitExtras(text string) (writtenRow, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &all); err != nil {
		return writtenRow{}, err
	}
	extras := map[string]json.RawMessage{}
	for name, v := range all {
		if strings.HasPrefix(name, extraPrefix) {
			extras[name] = v
			delete(all, name)
		}
	}
	record, err := json.Marshal(all)
	return writtenRow{record: record, extras: extras}, err
}

func flatten(works []stepWork, rows [][]writtenRow) []Written {
	var out []Written
	for i, w := range works {
		for r, row := range w.rows {
			out = append(out, Written{Step: i, Index: row.Index, Record: rows[i][r].record})
		}
	}
	return out
}

// mapErr is MapError with the unique indexes of the upsert key: a violation of one of them is a plain
// conflict, and a violation of any other names its constraint.
func (e *Executor) mapErr(err error, key string, own map[string]bool) *Error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && own[pg.ConstraintName] {
		return MapError(err, key, pg.ConstraintName)
	}
	return MapError(err, key, "")
}
