package txwrite

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// withColumns returns the tables with Columns read from the catalog for each one that has none, in one
// read-only transaction as the caller and one catalog query for all of them. A nested write needs every
// table's columns before it can build its plan (the lock guard and the rows' matches name columns), and
// a push that alters a table is seen by the next call because nothing is cached. A table the catalog
// has no columns for answers 400 invalid_input rather than failing later in SQL. The caller has already
// set the budget.
func (e *Executor) withColumns(ctx context.Context, id Identity, tables []Table) ([]Table, error) {
	if len(tables) == 0 {
		return nil, errInvalidInput("no tables to read")
	}
	out := slices.Clone(tables)
	var bare []int
	for i := range out {
		if out[i].Columns == nil {
			bare = append(bare, i)
		}
	}
	if len(bare) == 0 {
		return out, nil
	}
	tx, err := e.Begin(ctx, id, BeginOptions{ReadOnly: true, Method: http.MethodGet, Path: tables[0].path()})
	if err != nil {
		return nil, e.mapErr(err, "", nil)
	}
	defer tx.Close()
	if err := e.fillColumns(ctx, tx.Pgx(), out, bare); err != nil {
		return nil, err
	}
	return out, nil
}

// fillColumns sets Columns on the tables of out at the positions in bare, from one catalog query.
func (e *Executor) fillColumns(ctx context.Context, tx pgx.Tx, out []Table, bare []int) error {
	names := make([]string, len(bare))
	for n, i := range bare {
		names[n] = out[i].qualified()
	}
	found, err := catalogColumnsOf(ctx, tx, names)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == pgerrcode.UndefinedTable {
		return errInvalidInput("a table of the call does not exist")
	}
	if err != nil {
		return e.mapErr(err, "", nil)
	}
	for n, i := range bare {
		if len(found[n]) == 0 {
			return errInvalidInput("a table of the call has no columns")
		}
		out[i].Columns = found[n]
	}
	return nil
}

// catalogColumnsOf reads the columns of every table in names with one query: for each name, in order,
// the column to its format_type. A table with no columns has an empty map.
func catalogColumnsOf(ctx context.Context, tx pgx.Tx, names []string) ([]map[string]string, error) {
	// A failed Query is reported through the rows, so CollectRows returns it with any read error.
	rows, _ := tx.Query(ctx, catalogColumnsAllSQL, names)
	cols, err := pgx.CollectRows(rows, pgx.RowToStructByPos[tableColumn])
	if err != nil {
		return nil, err
	}
	out := make([]map[string]string, len(names))
	for i := range out {
		out[i] = map[string]string{}
	}
	for _, c := range cols {
		out[c.Table-1][c.Name] = c.Type
	}
	return out, nil
}

// tableColumn is one row of the batched column catalog: Table is the 1-based position in the names asked.
type tableColumn struct {
	Table      int
	Name, Type string
}

// JSONText is a JSON scalar as text, the form a Row.Match or a key is written in: a string unquoted, a
// number or boolean as written. Null, an object and an array are not scalars.
func JSONText(v []byte) (string, bool) { return jsonText(v) }

// RunWithColumns reads the columns of the tables that have none and then runs the plan build makes from
// them, under one Budget.Total: the catalog read and the write share the deadline, so a nested call
// answers within the budget the MCP's upstream timeout was sized for, not twice it.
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
