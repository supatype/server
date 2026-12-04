package txwrite

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
)

// WithColumns returns the tables with Columns read from the catalog for each one that has none, in one
// read-only transaction as the caller. A nested write needs every table's columns before it can build
// its plan (the lock guard and the rows' matches name columns), and a push that alters a table is seen
// by the next call because nothing is cached. A table the catalog has no columns for answers 400
// invalid_input rather than failing later in SQL.
func (e *Executor) WithColumns(ctx context.Context, id Identity, tables ...Table) ([]Table, error) {
	ctx, cancel := context.WithTimeout(ctx, e.cfg.Budget.Total)
	defer cancel()
	return e.withColumns(ctx, id, tables)
}

// withColumns is WithColumns under a budget the caller has already set.
func (e *Executor) withColumns(ctx context.Context, id Identity, tables []Table) ([]Table, error) {
	if len(tables) == 0 {
		return nil, errInvalidInput("no tables to read")
	}
	tx, err := e.Begin(ctx, id, BeginOptions{ReadOnly: true, Method: http.MethodGet, Path: tables[0].path()})
	if err != nil {
		return nil, e.mapErr(err, "", nil)
	}
	defer tx.Close()
	out := slices.Clone(tables)
	for i := range out {
		if out[i].Columns != nil {
			continue
		}
		cols, err := catalogColumns(ctx, tx.Pgx(), out[i])
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == pgerrcode.UndefinedTable {
			return nil, errInvalidInput("a table of the call does not exist")
		}
		if err != nil {
			return nil, e.mapErr(err, "", nil)
		}
		if len(cols) == 0 {
			return nil, errInvalidInput("a table of the call has no columns")
		}
		out[i].Columns = cols
	}
	return out, nil
}

// JSONText is a JSON scalar as text, the form a Row.Match or a key is written in: a string unquoted, a
// number or boolean as written. Null, an object and an array are not scalars.
func JSONText(v []byte) (string, bool) { return jsonText(v) }

// RunWithColumns is WithColumns and then Run of the plan build makes from the tables, under one
// Budget.Total: the catalog read and the write share the deadline, so a nested call answers within the
// budget the MCP's upstream timeout was sized for, not twice it.
func (e *Executor) RunWithColumns(ctx context.Context, id Identity, tables []Table, build func([]Table) (Plan, error)) ([]Written, error) {
	if err := e.Available(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, e.cfg.Budget.Total)
	defer cancel()
	filled, err := e.withColumns(ctx, id, tables)
	if err != nil {
		return nil, err
	}
	plan, err := build(filled)
	if err != nil {
		return nil, err
	}
	return e.run(ctx, id, plan, nil)
}
