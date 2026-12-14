// Package sync turns stored inbound events into rows of the app's own tables. A worker claims events
// from integrations.events, maps each body to the columns its model's source declares, and saves
// the row and its children in one transaction. When the tenant is not covered by the signature the
// row is refetched from the outside service first and the fetched record is what is saved.
//
// Everything written is named by the manifest: table and column names are quoted as identifiers and
// every value travels as a parameter.
package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/supatype/server/internal/integrations/spec"
)

// Target is the table a source writes to. The manifest keys a source by table, so the table comes
// from there; the schema is the project's.
type Target struct {
	Schema string
	Table  string
}

func (t Target) ident() string {
	schema := t.Schema
	if schema == "" {
		schema = "public"
	}
	return pgx.Identifier{schema, t.Table}.Sanitize()
}

// Incoming is one record on its way into a table: the tenant it belongs to (always from the
// verified event, never from the record), the object, and its version when the source declares one.
type Incoming struct {
	Tenant  string
	Object  any
	Version any
	// Session is the tenant's session values, read once for the batch the record belongs to. Rows
	// and children take their fromSession columns from it. Nil means the tenant holds none.
	Session map[string]any
}

// Row is column name to value, ready to be a statement's parameters.
type Row map[string]any

// Result says what an Apply or ApplyRows did.
type Result struct {
	// Saved is false when every row was older than the stored one and nothing changed.
	Saved bool
	// Children is how many child rows were written.
	Children int
}

// errNoID and errNoVersion mean the record cannot be saved as it stands, so a retry cannot help.
var (
	errNoID      = errors.New("the record has no id at the source's id path")
	errNoVersion = errors.New("the record has no version at the source's version path")
)

// Apply maps one record to its source's columns and saves it, and its children, inside tx. The
// row is saved only when its version is not older than the stored one.
func Apply(ctx context.Context, tx pgx.Tx, target Target, src spec.Source, in Incoming) (Result, error) {
	row, err := MapRow(src, in)
	if err != nil {
		return Result{}, err
	}
	return ApplyRows(ctx, tx, target, src, in, []Row{row})
}

// MapRow builds the row for a record: the key columns, the version, the mapped columns and the
// whole object in the keep column. A path that leads nowhere maps to NULL.
func MapRow(src spec.Source, in Incoming) (Row, error) {
	id, ok := spec.Get(in.Object, src.ID)
	if !ok || id == nil {
		return nil, errNoID
	}
	row := Row{src.Columns.ID: scalar(id)}
	if src.Columns.Tenant != "" {
		row[src.Columns.Tenant] = in.Tenant
	}
	if src.Columns.Version != "" && in.Version != nil {
		row[src.Columns.Version] = scalar(in.Version)
	}
	for col, path := range src.Map {
		if _, taken := row[col]; taken || col == src.Columns.Version {
			continue
		}
		v, _ := spec.Get(in.Object, path)
		row[col] = scalar(v)
	}
	if src.Keep != "" {
		raw, err := json.Marshal(in.Object)
		if err != nil {
			return nil, fmt.Errorf("the record cannot be kept as JSON: %w", err)
		}
		row[src.Keep] = raw
	}
	return row, nil
}

// ApplyRows saves rows (each carrying the source's id column) and, for the row that is the record
// itself, its children. A row older than the stored one is skipped and its children are not
// written. Whatever a row says about the tenant column, it is saved with in.Tenant, the tenant of
// the connection being synced (decision 25), and its fromSession columns come from in.Session
// (decision 37).
func ApplyRows(ctx context.Context, tx pgx.Tx, target Target, src spec.Source, in Incoming, rows []Row) (Result, error) {
	var res Result
	recordID, _ := spec.Get(in.Object, src.ID)
	for _, row := range rows {
		saved, err := upsertRow(ctx, tx, target, src, stampRow(src, in, row))
		if err != nil {
			return res, err
		}
		if !saved {
			continue
		}
		res.Saved = true
		if rowText(row[src.Columns.ID]) != rowText(scalar(recordID)) {
			continue
		}
		n, err := applyChildren(ctx, tx, target.Schema, src, in, rowText(row[src.Columns.ID]))
		res.Children += n
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

// stampRow sets the model's tenant column and its fromSession columns on a copy of the row.
func stampRow(src spec.Source, in Incoming, row Row) Row {
	return stampSession(src.Columns.FromSession, in.Session, stampTenant(src, in.Tenant, row))
}

// stampTenant returns the row with the model's tenant column set to tenant. The caller's row is not
// changed. A model with no tenant column is all one tenant's, and the row is returned as it is.
func stampTenant(src spec.Source, tenant string, row Row) Row {
	if src.Columns.Tenant == "" {
		return row
	}
	out := make(Row, len(row)+1)
	for col, v := range row {
		out[col] = v
	}
	out[src.Columns.Tenant] = tenant
	return out
}

// upsertRow writes one row on the unique (tenant, id) index. With a version column the update runs
// only when the stored version is empty or not newer than the incoming one.
func upsertRow(ctx context.Context, tx pgx.Tx, target Target, src spec.Source, row Row) (bool, error) {
	guard := ""
	if _, ok := row[src.Columns.Version]; src.Columns.Version != "" && ok {
		guard = src.Columns.Version
	}
	sql, args := upsertStatement(target.ident(), conflictColumns(src.Columns.Tenant, src.Columns.ID), row, guard)
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return false, fmt.Errorf("save row: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func conflictColumns(tenant, id string) []string {
	if tenant == "" {
		return []string{id}
	}
	return []string{tenant, id}
}

// upsertStatement builds INSERT .. ON CONFLICT .. DO UPDATE for a row. Columns are the conflict
// columns first and the rest in name order, so the statement is the same for the same row shape.
// versionCol, when not empty, adds the guard that keeps a newer stored row.
func upsertStatement(table string, conflict []string, row Row, versionCol string) (string, []any) {
	cols := append([]string{}, conflict...)
	var rest []string
	for col := range row {
		if !contains(conflict, col) {
			rest = append(rest, col)
		}
	}
	sort.Strings(rest)
	cols = append(cols, rest...)
	args := make([]any, len(cols))
	marks := make([]string, len(cols))
	for i, col := range cols {
		args[i] = row[col]
		marks[i] = fmt.Sprintf("$%d", i+1)
	}
	// Every name below went through pgx.Identifier.Sanitize and every value is a parameter.
	sql := "INSERT INTO " + table + " AS t (" + quoteAll(cols) + ") VALUES (" + strings.Join(marks, ", ") +
		") ON CONFLICT (" + quoteAll(conflict) + ") DO UPDATE SET " + setList(conflict, rest)
	if versionCol != "" {
		q := pgx.Identifier{versionCol}.Sanitize()
		sql += " WHERE t." + q + " IS NULL OR EXCLUDED." + q + " >= t." + q
	}
	return sql, args
}

func setList(conflict, rest []string) string {
	if len(rest) == 0 {
		q := pgx.Identifier{conflict[len(conflict)-1]}.Sanitize()
		return q + " = EXCLUDED." + q
	}
	parts := make([]string, len(rest))
	for i, col := range rest {
		q := pgx.Identifier{col}.Sanitize()
		parts[i] = q + " = EXCLUDED." + q
	}
	return strings.Join(parts, ", ")
}

func quoteAll(cols []string) string {
	q := make([]string, len(cols))
	for i, col := range cols {
		q[i] = pgx.Identifier{col}.Sanitize()
	}
	return strings.Join(q, ", ")
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Remove deletes a record and its children by (tenant, id) and reports how many parent rows went.
func Remove(ctx context.Context, tx pgx.Tx, target Target, src spec.Source, tenant, id string) (int64, error) {
	for _, child := range src.Children {
		sql, args := childDeleteAll(Target{Schema: target.Schema, Table: child.Table}.ident(), child, tenant, id)
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			return 0, fmt.Errorf("remove children: %w", err)
		}
	}
	sql, args := deleteStatement(target.ident(), src.Columns.Tenant, src.Columns.ID, tenant, id)
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return 0, fmt.Errorf("remove row: %w", err)
	}
	return tag.RowsAffected(), nil
}

func deleteStatement(table, tenantCol, idCol, tenant, id string) (string, []any) {
	if tenantCol == "" {
		return "DELETE FROM " + table + " WHERE " + pgx.Identifier{idCol}.Sanitize() + " = $1", []any{id}
	}
	return "DELETE FROM " + table + " WHERE " + pgx.Identifier{tenantCol}.Sanitize() + " = $1 AND " +
		pgx.Identifier{idCol}.Sanitize() + " = $2", []any{tenant, id}
}

// scalar turns a decoded JSON value into a statement parameter. A number travels as its text, so no
// precision is lost and the column's own type reads it; an object or a list travels as JSON for a
// json column.
func scalar(v any) any {
	switch x := v.(type) {
	case json.Number:
		return x.String()
	case map[string]any, []any:
		raw, err := json.Marshal(x)
		if err != nil {
			return nil
		}
		return raw
	}
	return v
}

// rowText is the text of a key value, for comparing ids and for text parameters.
func rowText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	}
	return fmt.Sprint(v)
}
