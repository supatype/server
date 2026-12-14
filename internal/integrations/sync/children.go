package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/supatype/server/internal/integrations/spec"
)

var (
	errChildNotList = errors.New("a child path does not lead to a list")
	errChildNoID    = errors.New("a child item has no id at the child's id path")
)

// applyChildren replaces each child list of a saved record as a set: the incoming items are upserted
// and the parent's other child rows are deleted. A list the record does not carry is an empty one.
func applyChildren(ctx context.Context, tx pgx.Tx, schema string, src spec.Source, in Incoming, parentID string) (int, error) {
	written := 0
	for _, child := range src.Children {
		n, err := replaceChildren(ctx, tx, schema, child, in, parentID)
		written += n
		if err != nil {
			return written, fmt.Errorf("child table %s: %w", child.Table, err)
		}
	}
	return written, nil
}

func replaceChildren(ctx context.Context, tx pgx.Tx, schema string, child spec.Child, in Incoming, parentID string) (int, error) {
	items, err := childItems(in.Object, child.Path)
	if err != nil {
		return 0, err
	}
	target := Target{Schema: schema, Table: child.Table}
	conflict := conflictColumns(child.Columns.Tenant, child.Columns.ID)
	kept := make([]string, 0, len(items))
	for _, item := range items {
		row, err := childRow(child, in.Tenant, parentID, item)
		if err != nil {
			return 0, err
		}
		row = stampSession(child.Columns.FromSession, in.Session, row)
		sql, args := upsertStatement(target.ident(), conflict, row, "")
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			return 0, fmt.Errorf("save child: %w", err)
		}
		kept = append(kept, rowText(row[child.Columns.ID]))
	}
	sql, args := childDeleteMissing(target.ident(), child, in.Tenant, parentID, kept)
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return 0, fmt.Errorf("drop old children: %w", err)
	}
	return len(items), nil
}

func childItems(obj any, path string) ([]any, error) {
	v, ok := spec.Get(obj, path)
	if !ok || v == nil {
		return nil, nil
	}
	items, ok := v.([]any)
	if !ok {
		return nil, errChildNotList
	}
	return items, nil
}

func childRow(child spec.Child, tenant, parentID string, item any) (Row, error) {
	id, ok := spec.Get(item, child.ID)
	if !ok || id == nil {
		return nil, errChildNoID
	}
	row := Row{child.Columns.ID: scalar(id), child.ParentColumn: parentID}
	if child.Columns.Tenant != "" {
		row[child.Columns.Tenant] = tenant
	}
	for col, path := range child.Map {
		if _, taken := row[col]; taken {
			continue
		}
		v, _ := spec.Get(item, path)
		row[col] = scalar(v)
	}
	if child.Keep != "" {
		raw, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("a child cannot be kept as JSON: %w", err)
		}
		row[child.Keep] = raw
	}
	return row, nil
}

// childScope is the WHERE of every child statement: this parent, and this tenant when the table has
// a tenant column. It returns the arguments it used, so the caller numbers what follows.
func childScope(child spec.Child, tenant, parentID string) (string, []any) {
	where := " WHERE " + pgx.Identifier{child.ParentColumn}.Sanitize() + " = $1"
	args := []any{parentID}
	if child.Columns.Tenant != "" {
		where += " AND " + pgx.Identifier{child.Columns.Tenant}.Sanitize() + " = $2"
		args = append(args, tenant)
	}
	return where, args
}

// childDeleteAll deletes every child row of a parent.
func childDeleteAll(table string, child spec.Child, tenant, parentID string) (string, []any) {
	where, args := childScope(child, tenant, parentID)
	return "DELETE FROM " + table + where, args
}

// childDeleteMissing deletes the parent's child rows whose id is not in kept.
func childDeleteMissing(table string, child spec.Child, tenant, parentID string, kept []string) (string, []any) {
	where, args := childScope(child, tenant, parentID)
	args = append(args, kept)
	mark := fmt.Sprintf("$%d", len(args))
	return "DELETE FROM " + table + where + " AND " + pgx.Identifier{child.Columns.ID}.Sanitize() +
		"::text <> ALL(" + mark + "::text[])", args
}
