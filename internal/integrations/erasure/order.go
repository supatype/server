package erasure

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// edge says child has a foreign key to parent, so child's rows must go first.
type edge struct{ child, parent string }

// deleteOrder puts tables in the order their rows can be deleted: a table with a foreign key to
// another goes before it. The keys are read from pg_constraint now, not remembered from the push.
func (e *Eraser) deleteOrder(ctx context.Context, tables []string) ([]string, error) {
	if len(tables) < 2 {
		return tables, nil
	}
	edges, err := e.readEdges(ctx, tables)
	if err != nil {
		return nil, err
	}
	return orderChildrenFirst(tables, edges)
}

// readEdges reads the foreign keys that join the given tables to each other.
func (e *Eraser) readEdges(ctx context.Context, tables []string) ([]edge, error) {
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("erasure: read foreign keys: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx,
		"SELECT child.relname::text, parent.relname::text FROM pg_constraint con"+
			" JOIN pg_class child ON child.oid = con.conrelid"+
			" JOIN pg_class parent ON parent.oid = con.confrelid"+
			" JOIN pg_namespace ns ON ns.oid = child.relnamespace AND ns.oid = parent.relnamespace"+
			" WHERE con.contype = 'f' AND ns.nspname = $1 AND child.oid <> parent.oid"+
			" AND child.relname::text = ANY($2::text[]) AND parent.relname::text = ANY($2::text[])",
		e.schema, tables)
	if err != nil {
		return nil, fmt.Errorf("erasure: read foreign keys: %w", err)
	}
	defer rows.Close()
	var out []edge
	for rows.Next() {
		var x edge
		if err := rows.Scan(&x.child, &x.parent); err != nil {
			return nil, fmt.Errorf("erasure: read foreign keys: %w", err)
		}
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("erasure: read foreign keys: %w", err)
	}
	return out, nil
}

// orderChildrenFirst sorts tables so every child comes before the parent it references. Ties keep
// name order, so the result is the same on every call. A cycle cannot be deleted in any order and is
// refused naming its tables.
func orderChildrenFirst(tables []string, edges []edge) ([]string, error) {
	waiting := map[string]int{}
	parentsOf := map[string][]string{}
	for _, t := range tables {
		waiting[t] = 0
	}
	for _, x := range edges {
		if _, ok := waiting[x.parent]; !ok {
			continue
		}
		if _, ok := waiting[x.child]; !ok || x.child == x.parent {
			continue
		}
		waiting[x.parent]++
		parentsOf[x.child] = append(parentsOf[x.child], x.parent)
	}
	out := make([]string, 0, len(tables))
	for len(out) < len(tables) {
		ready := readyTables(waiting)
		if len(ready) == 0 {
			return nil, fmt.Errorf("erasure: tables reference each other in a cycle, so no delete order exists: %s", strings.Join(remaining(waiting), ", "))
		}
		for _, t := range ready {
			out = append(out, t)
			delete(waiting, t)
			for _, p := range parentsOf[t] {
				if _, ok := waiting[p]; ok {
					waiting[p]--
				}
			}
		}
	}
	return out, nil
}

// readyTables are the tables with no child left to delete, in name order.
func readyTables(waiting map[string]int) []string {
	var ready []string
	for t, n := range waiting {
		if n == 0 {
			ready = append(ready, t)
		}
	}
	sort.Strings(ready)
	return ready
}

func remaining(waiting map[string]int) []string {
	names := make([]string, 0, len(waiting))
	for t := range waiting {
		names = append(names, t)
	}
	sort.Strings(names)
	return names
}
