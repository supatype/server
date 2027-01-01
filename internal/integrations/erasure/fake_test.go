package erasure

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/spec"
)

// stmt is one statement a fake transaction received.
type stmt struct {
	sql  string
	args []any
}

// script decides what the fake database answers. A nil field answers with an empty result.
type script struct {
	// exec answers an UPDATE or DELETE with the rows it affected.
	exec func(s stmt) (int64, error)
	// query answers a multi-row SELECT with rows of values.
	query func(s stmt) ([][]any, error)
	// queryRow answers a single-row SELECT.
	queryRow func(s stmt) ([]any, error)
	// emails answers whether the project keeps sent emails. Most do not.
	emails bool
	// commitErr is returned by Commit.
	commitErr error
	// beginErr is returned by Begin.
	beginErr error
}

// fakeDB hands out fakeTx values that share one script and one log of what happened.
type fakeDB struct {
	mu     sync.Mutex
	script script
	txs    []*fakeTx
}

func (d *fakeDB) Begin(context.Context) (pgx.Tx, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.script.beginErr != nil {
		return nil, d.script.beginErr
	}
	tx := &fakeTx{script: d.script}
	d.txs = append(d.txs, tx)
	return tx, nil
}

// statements are every statement of every transaction, in order.
func (d *fakeDB) statements() []stmt {
	var out []stmt
	for _, tx := range d.txs {
		out = append(out, tx.stmts...)
	}
	return out
}

// updates are the UPDATE and DELETE statements, which are the ones that change data.
func (d *fakeDB) writes() []stmt {
	var out []stmt
	for _, s := range d.statements() {
		if strings.HasPrefix(s.sql, "UPDATE") || strings.HasPrefix(s.sql, "DELETE") {
			out = append(out, s)
		}
	}
	return out
}

type fakeTx struct {
	pgx.Tx
	script     script
	stmts      []stmt
	committed  bool
	rolledBack bool
}

func (t *fakeTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	s := stmt{sql: sql, args: args}
	t.stmts = append(t.stmts, s)
	if t.script.exec == nil {
		return pgconn.NewCommandTag("UPDATE 0"), nil
	}
	n, err := t.script.exec(s)
	return pgconn.NewCommandTag(fmt.Sprintf("UPDATE %d", n)), err
}

func (t *fakeTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	s := stmt{sql: sql, args: args}
	t.stmts = append(t.stmts, s)
	if t.script.query == nil {
		return &fakeRows{}, nil
	}
	rows, err := t.script.query(s)
	if err != nil {
		return nil, err
	}
	return &fakeRows{rows: rows, at: -1}, nil
}

func (t *fakeTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	s := stmt{sql: sql, args: args}
	if sql == emailKeySQL {
		key := []string{}
		if t.script.emails {
			key = append(key, "id")
		}
		return fakeRow{values: []any{key}}
	}
	t.stmts = append(t.stmts, s)
	if t.script.queryRow == nil {
		return fakeRow{values: []any{true}}
	}
	values, err := t.script.queryRow(s)
	return fakeRow{values: values, err: err}
}

func (t *fakeTx) Commit(context.Context) error {
	if t.script.commitErr != nil {
		return t.script.commitErr
	}
	t.committed = true
	return nil
}

func (t *fakeTx) Rollback(context.Context) error {
	t.rolledBack = true
	return nil
}

type fakeRow struct {
	values []any
	err    error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return assign(dest, r.values)
}

type fakeRows struct {
	pgx.Rows
	rows [][]any
	at   int
}

func (r *fakeRows) Next() bool {
	r.at++
	return r.at < len(r.rows)
}

func (r *fakeRows) Scan(dest ...any) error { return assign(dest, r.rows[r.at]) }
func (r *fakeRows) Close()                 {}
func (r *fakeRows) Err() error             { return nil }

// assign copies values into the pointers dest, for the types the package scans.
func assign(dest []any, values []any) error {
	if len(dest) != len(values) {
		return errors.New("fake: wrong number of columns")
	}
	for i, d := range dest {
		switch p := d.(type) {
		case *string:
			*p = values[i].(string)
		case *[]string:
			*p = values[i].([]string)
		case *bool:
			*p = values[i].(bool)
		default:
			return fmt.Errorf("fake: cannot scan into %T", d)
		}
	}
	return nil
}

// newTestEraser builds an Eraser on a fake database with a manifest of the given entries, and the
// log lines it writes captured.
func newTestEraser(db *fakeDB, rules map[string]spec.Erasure) (*Eraser, *logtest.Hook) {
	e := New(db, func() *spec.Set { return &spec.Set{Erasure: rules} }, "workspace")
	logger, hook := logtest.NewNullLogger()
	e.log = logrus.NewEntry(logger)
	return e, hook
}

// columnsFor answers the column read of a table with the given columns.
func columnsFor(cols map[string]column) [][]any {
	var rows [][]any
	for name, c := range cols {
		rows = append(rows, []any{name, c.nullable, c.dataType})
	}
	return rows
}
