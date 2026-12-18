package tablefeed

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
)

// Querier is the read path to the project's Postgres. *pgxpool.Pool satisfies it.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// claimOnly are the functions a row policy may call without reading any table: they only read the
// caller's claims. A policy that calls any other function outside pg_catalog could read anything, so
// its table counts as depending on every table.
var claimOnly = map[string]bool{
	"auth.uid": true, "auth.role": true, "auth.roles": true, "auth.jwt": true,
	"auth.email": true, "auth.claim": true, "auth.claim_text": true,
}

const (
	baseTablesSQL = `SELECT n.nspname, c.relname
	                   FROM pg_class c
	                   JOIN pg_namespace n ON n.oid = c.relnamespace
	                  WHERE c.relkind IN ('r', 'p')
	                    AND n.nspname NOT IN ('pg_catalog', 'information_schema')
	                    AND n.nspname NOT LIKE 'pg\_toast%'`

	// What each row policy refers to besides its own table. A view or foreign table is reported with
	// its kind, because what it reads is not known from here.
	policyRelationsSQL = `SELECT tn.nspname, tc.relname, dn.nspname, dc.relname, dc.relkind::text
	                        FROM pg_policy p
	                        JOIN pg_class tc ON tc.oid = p.polrelid
	                        JOIN pg_namespace tn ON tn.oid = tc.relnamespace
	                        JOIN pg_depend d ON d.classid = 'pg_policy'::regclass AND d.objid = p.oid
	                                        AND d.refclassid = 'pg_class'::regclass AND d.refobjid <> p.polrelid
	                        JOIN pg_class dc ON dc.oid = d.refobjid
	                        JOIN pg_namespace dn ON dn.oid = dc.relnamespace`

	// The functions and operators a policy calls that are not part of the catalogue.
	policyCallsSQL = `SELECT tn.nspname, tc.relname, fn.nspname, f.proname
	                    FROM pg_policy p
	                    JOIN pg_class tc ON tc.oid = p.polrelid
	                    JOIN pg_namespace tn ON tn.oid = tc.relnamespace
	                    JOIN pg_depend d ON d.classid = 'pg_policy'::regclass AND d.objid = p.oid
	                                    AND d.refclassid = 'pg_proc'::regclass
	                    JOIN pg_proc f ON f.oid = d.refobjid
	                    JOIN pg_namespace fn ON fn.oid = f.pronamespace
	                   WHERE fn.nspname <> 'pg_catalog'
	                  UNION ALL
	                  SELECT tn.nspname, tc.relname, o_n.nspname, o.oprname
	                    FROM pg_policy p
	                    JOIN pg_class tc ON tc.oid = p.polrelid
	                    JOIN pg_namespace tn ON tn.oid = tc.relnamespace
	                    JOIN pg_depend d ON d.classid = 'pg_policy'::regclass AND d.objid = p.oid
	                                    AND d.refclassid = 'pg_operator'::regclass
	                    JOIN pg_operator o ON o.oid = d.refobjid
	                    JOIN pg_namespace o_n ON o_n.oid = o.oprnamespace
	                   WHERE o_n.nspname <> 'pg_catalog'`
)

// snapshot is what the database said at one moment: the base tables, and for each the tables its row
// policies read, followed through the policies of those tables in turn.
type snapshot struct {
	known      map[string]bool
	reads      map[string][]string
	everything map[string]bool
}

// Policies is the server's view of which tables a read of a table also depends on. It is read on every
// cacheable request and replaced whole by Refresh, never edited, so a request sees one consistent
// picture.
type Policies struct {
	snap atomic.Pointer[snapshot]
}

// Loaded reports whether a refresh has ever succeeded.
func (p *Policies) Loaded() bool { return p.snap.Load() != nil }

// Refresh reads the catalogue and replaces the snapshot. On an error the previous snapshot stays.
func (p *Policies) Refresh(ctx context.Context, q Querier) error {
	known, err := readBaseTables(ctx, q)
	if err != nil {
		return fmt.Errorf("reading base tables: %w", err)
	}
	direct := map[string]map[string]bool{}
	everything := map[string]bool{}
	if err := readPolicyRelations(ctx, q, direct, everything); err != nil {
		return fmt.Errorf("reading what row policies read: %w", err)
	}
	if err := readPolicyCalls(ctx, q, everything); err != nil {
		return fmt.Errorf("reading what row policies call: %w", err)
	}
	p.snap.Store(closeOver(known, direct, everything))
	return nil
}

func readBaseTables(ctx context.Context, q Querier) (map[string]bool, error) {
	known := map[string]bool{}
	err := scanRows(ctx, q, baseTablesSQL, 2, func(c []string) { known[Key(c[0], c[1])] = true })
	return known, err
}

func readPolicyRelations(ctx context.Context, q Querier, direct map[string]map[string]bool, everything map[string]bool) error {
	return scanRows(ctx, q, policyRelationsSQL, 5, func(c []string) {
		owner, target := Key(c[0], c[1]), Key(c[2], c[3])
		switch c[4] {
		case "r", "p":
			if direct[owner] == nil {
				direct[owner] = map[string]bool{}
			}
			direct[owner][target] = true
		case "v", "m", "f":
			everything[owner] = true
		}
	})
}

func readPolicyCalls(ctx context.Context, q Querier, everything map[string]bool) error {
	return scanRows(ctx, q, policyCallsSQL, 4, func(c []string) {
		if !claimOnly[Key(c[2], c[3])] {
			everything[Key(c[0], c[1])] = true
		}
	})
}

// scanRows runs sql and hands each row's n text columns to each.
func scanRows(ctx context.Context, q Querier, sql string, n int, each func([]string)) error {
	rows, err := q.Query(ctx, sql)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		cols := make([]string, n)
		dest := make([]any, n)
		for i := range cols {
			dest[i] = &cols[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		each(cols)
	}
	return rows.Err()
}

// closeOver follows policies through policies: a table whose policy reads another table is read
// through that table's own policies too, since they apply to the read. Anything that reaches a table
// that depends on everything depends on everything.
func closeOver(known map[string]bool, direct map[string]map[string]bool, everything map[string]bool) *snapshot {
	s := &snapshot{known: known, reads: map[string][]string{}, everything: map[string]bool{}}
	for table := range known {
		seen := map[string]bool{}
		if walk(table, direct, everything, seen) {
			s.everything[table] = true
			continue
		}
		delete(seen, table)
		if len(seen) > 0 {
			s.reads[table] = SortedKeys(seen)
		}
	}
	return s
}

// walk collects every table reachable from table into seen, and reports whether any of them depends
// on everything.
func walk(table string, direct map[string]map[string]bool, everything map[string]bool, seen map[string]bool) bool {
	if seen[table] {
		return false
	}
	seen[table] = true
	all := everything[table]
	for next := range direct[table] {
		if walk(next, direct, everything, seen) {
			all = true
		}
	}
	return all
}

// Resolve is the set of tables a read of tables depends on: those, and everything their policies read.
// everything is true when any of them depends on every table. ok is false when the snapshot has not
// loaded or a table is not a base table the database has, in which case nothing is known about it.
func (p *Policies) Resolve(tables []string) (keys []string, everything, ok bool) {
	s := p.snap.Load()
	if s == nil {
		return nil, false, false
	}
	set := make(map[string]bool, len(tables))
	for _, t := range tables {
		if !s.known[t] {
			return nil, false, false
		}
		set[t] = true
		if s.everything[t] {
			everything = true
		}
		for _, r := range s.reads[t] {
			set[r] = true
		}
	}
	return SortedKeys(set), everything, true
}
