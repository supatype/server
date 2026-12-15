package siterebuild

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// These tests need no database. faultDB stands where the pool does, answers every statement with
// success and no rows, and fails or fills the statements a test names, so each error path of the
// store and the loop can be driven on its own.

var errBoom = errors.New("boom")

// rule changes the answer to every statement containing match. The first rule that matches wins.
type rule struct {
	match   string
	err     error
	rows    int              // a Query answers this many rows
	present bool             // a QueryRow finds a row, scanned as zero values
	fill    func(dest []any) // sets values on the destinations of a found row
	scanErr error            // the error a row or rows give when scanned
	after   func()           // runs when the statement is made
	nth     int              // only the nth statement that matches is changed, counting from 1
	matched int
}

type faultDB struct {
	mu       sync.Mutex
	rules    []rule
	begin    error
	commit   error
	made     []string
	rollback int
}

func newFaulty(rules ...rule) *faultDB { return &faultDB{rules: rules} }

func (f *faultDB) store() *Store { return &Store{pool: f} }

// saw reports whether a statement containing part was made.
func (f *faultDB) saw(part string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, sql := range f.made {
		if strings.Contains(sql, part) {
			return true
		}
	}
	return false
}

func (f *faultDB) hit(sql string) rule {
	f.mu.Lock()
	f.made = append(f.made, sql)
	f.mu.Unlock()
	for i := range f.rules {
		r := &f.rules[i]
		if !strings.Contains(sql, r.match) {
			continue
		}
		r.matched++
		if r.nth > 0 && r.matched != r.nth {
			continue
		}
		if r.after != nil {
			r.after()
		}
		return *r
	}
	return rule{}
}

func (f *faultDB) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, f.hit(sql).err
}

func (f *faultDB) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	r := f.hit(sql)
	if r.err != nil {
		return nil, r.err
	}
	return &fakeRows{left: r.rows, scanErr: r.scanErr}, nil
}

func (f *faultDB) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	r := f.hit(sql)
	switch {
	case r.err != nil:
		return fakeRow{err: r.err}
	case r.present:
		return fakeRow{fill: r.fill, err: r.scanErr}
	}
	return fakeRow{err: pgx.ErrNoRows}
}

func (f *faultDB) Begin(context.Context) (pgx.Tx, error) {
	if f.begin != nil {
		return nil, f.begin
	}
	return &fakeTx{db: f}, nil
}

type fakeRow struct {
	err  error
	fill func(dest []any)
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err == nil && r.fill != nil {
		r.fill(dest)
	}
	return r.err
}

// fakeRows is a Query's answer: left rows, each scanned with scanErr.
type fakeRows struct {
	left    int
	scanErr error
	err     error
}

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return r.err }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) Values() ([]any, error)                       { return nil, nil }
func (r *fakeRows) RawValues() [][]byte                          { return nil }
func (r *fakeRows) Conn() *pgx.Conn                              { return nil }
func (r *fakeRows) Scan(...any) error                            { return r.scanErr }
func (r *fakeRows) Next() bool {
	if r.left == 0 {
		return false
	}
	r.left--
	return true
}

// fakeTx is a transaction on the same fake database. Only what the store calls is implemented.
type fakeTx struct {
	pgx.Tx
	db *faultDB
}

func (t *fakeTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return t.db.Exec(ctx, sql, args...)
}

func (t *fakeTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return t.db.Query(ctx, sql, args...)
}

func (t *fakeTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return t.db.QueryRow(ctx, sql, args...)
}

func (t *fakeTx) Commit(context.Context) error { return t.db.commit }

func (t *fakeTx) Rollback(context.Context) error {
	t.db.mu.Lock()
	t.db.rollback++
	t.db.mu.Unlock()
	return nil
}
