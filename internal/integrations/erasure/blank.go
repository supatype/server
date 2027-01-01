package erasure

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/supatype/server/internal/integrations/spec"
)

// column is what blanking needs to know of one column.
type column struct {
	nullable bool
	dataType string
}

// blank blanks the personal columns of one table for one subject and returns how many rows changed.
// A row already blank is not matched, so a second call reports 0.
func (e *Eraser) blank(ctx context.Context, tx pgx.Tx, table string, rule spec.Erasure, match, tenant, subject string) (int64, error) {
	cols, err := readColumns(ctx, tx, e.schema, table)
	if err != nil {
		return 0, err
	}
	sets, changed, err := blankPlan(rule.Personal, cols)
	if err != nil {
		return 0, err
	}
	where, about := subjectWhere("r.", match, rule.Tenant, tenant, subject)
	if err := e.eraseEmails(ctx, tx, table, where, about...); err != nil {
		return 0, err
	}
	sql, args := subjectSQL(qualify(e.schema, table), rule, match, sets, changed, tenant, subject)
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return 0, fmt.Errorf("update: %w", err)
	}
	return tag.RowsAffected(), nil
}

// subjectSQL is the UPDATE for one table: set every personal column to its blank value, for the rows
// whose match column (the subject column, or the subject fallback column) equals the subject, and of
// the tenant when the table names a tenant column, that are not blank yet.
func subjectSQL(qualified string, rule spec.Erasure, match string, sets, changed []string, tenant, subject string) (string, []any) {
	where, args := subjectWhere("", match, rule.Tenant, tenant, subject)
	return "UPDATE " + qualified + " SET " + strings.Join(sets, ", ") + " WHERE " + where + " AND (" + strings.Join(changed, " OR ") + ")", args
}

// readColumns reads the table's columns at call time, so a column added or made NOT NULL since the
// push is seen.
func readColumns(ctx context.Context, tx pgx.Tx, schema, table string) (map[string]column, error) {
	rows, err := tx.Query(ctx,
		"SELECT column_name::text, is_nullable::text = 'YES', data_type::text FROM information_schema.columns"+
			" WHERE table_schema::text = $1::text AND table_name::text = $2::text",
		schema, table)
	if err != nil {
		return nil, fmt.Errorf("read columns: %w", err)
	}
	defer rows.Close()
	out := map[string]column{}
	for rows.Next() {
		var name string
		var c column
		if err := rows.Scan(&name, &c.nullable, &c.dataType); err != nil {
			return nil, fmt.Errorf("read columns: %w", err)
		}
		out[name] = c
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read columns: %w", err)
	}
	return out, nil
}

// blankPlan returns, for each personal column, its assignment and the test that the column is not
// blank yet. A column the table lacks, or a NOT NULL column with no natural blank value, is refused
// by name so nothing is half erased.
func blankPlan(personal []string, cols map[string]column) (sets, changed []string, err error) {
	for _, name := range personal {
		info, ok := cols[name]
		if !ok {
			return nil, nil, fmt.Errorf("column %q does not exist", name)
		}
		value, test, ok := blankValue(pgx.Identifier{name}.Sanitize(), info)
		if !ok {
			return nil, nil, fmt.Errorf("column %q is NOT NULL and a %s has no blank value; make it nullable or leave it out of erasure.personal", name, info.dataType)
		}
		sets = append(sets, pgx.Identifier{name}.Sanitize()+" = "+value)
		changed = append(changed, test)
	}
	return sets, changed, nil
}

// blankValue is the value a column is set to and the test that it is not that value yet. A nullable
// column becomes NULL; a NOT NULL text becomes the empty string, and a NOT NULL json or array its
// empty form. Anything else has no blank value.
func blankValue(quoted string, c column) (value, notYet string, ok bool) {
	switch {
	case c.nullable:
		return "NULL", quoted + " IS NOT NULL", true
	case c.dataType == "text" || c.dataType == "character varying" || c.dataType == "character":
		return "''", quoted + " <> ''", true
	case c.dataType == "jsonb":
		return "'{}'::jsonb", quoted + "::text <> '{}'", true
	case c.dataType == "json":
		return "'{}'::json", quoted + "::text <> '{}'", true
	case c.dataType == "ARRAY":
		return "'{}'", quoted + "::text <> '{}'", true
	}
	return "", "", false
}
