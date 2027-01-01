package tablefeed

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
)

// Querier is the read path to the project's Postgres. *pgxpool.Pool satisfies it.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// txBeginner is what a pool offers beyond Querier. A catalogue snapshot is read in one transaction so
// that its queries describe one moment.
type txBeginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// claimOnly are the functions a row policy may call without reading any table: they only read the
// caller's claims. A policy that calls any other function outside pg_catalog could read anything, so
// its table counts as depending on every table.
var claimOnly = map[string]bool{
	"auth.uid": true, "auth.role": true, "auth.roles": true, "auth.jwt": true,
	"auth.email": true, "auth.claim": true, "auth.claim_text": true,
}

// excludedSchemas are not tables of the project.
const excludedSchemas = `n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_toast%'`

const (
	// Base tables the feed names when they are written. A plain inheritance parent is left out: the
	// worker names the child that was written and not its parent, so a read of the parent cannot be
	// cleared by a write to a child. A partitioned parent is named along with the written leaf.
	baseTablesSQL = `SELECT n.nspname, c.relname
	                   FROM pg_class c
	                   JOIN pg_namespace n ON n.oid = c.relnamespace
	                  WHERE c.relkind IN ('r', 'p')
	                    AND NOT (c.relkind = 'r' AND EXISTS (SELECT 1 FROM pg_inherits i WHERE i.inhparent = c.oid))
	                    AND ` + excludedSchemas

	// The real columns of those tables. A name that is not one is a computed field.
	columnsSQL = `SELECT n.nspname, c.relname, a.attname
	                FROM pg_attribute a
	                JOIN pg_class c ON c.oid = a.attrelid
	                JOIN pg_namespace n ON n.oid = c.relnamespace
	               WHERE c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped
	                 AND ` + excludedSchemas

	// The foreign keys, which are the direct relationships an embed may follow.
	foreignKeysSQL = `SELECT cn.nspname, c.relname, fn.nspname, f.relname
	                    FROM pg_constraint k
	                    JOIN pg_class c ON c.oid = k.conrelid
	                    JOIN pg_namespace cn ON cn.oid = c.relnamespace
	                    JOIN pg_class f ON f.oid = k.confrelid
	                    JOIN pg_namespace fn ON fn.oid = f.relnamespace
	                   WHERE k.contype = 'f'`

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

	// One short string that changes when anything the snapshot is built from changes: the policies
	// and what they say, the foreign keys, the columns, inheritance and the set of tables, row level
	// security switches, table and column grants, function and schema grants, security labels and
	// role memberships. Cheap enough to ask every few seconds, which is what lets a change made by
	// hand outside a push be noticed.
	fingerprintSQL = `SELECT md5(
	    (SELECT coalesce(string_agg(p.oid::text || ':' || p.polrelid::text || ':' || p.polname || ':'
	                    || p.polcmd::text || ':' || p.polpermissive::text || ':' || p.polroles::text || ':'
	                    || coalesce(pg_get_expr(p.polqual, p.polrelid), '') || ':'
	                    || coalesce(pg_get_expr(p.polwithcheck, p.polrelid), ''), ',' ORDER BY p.oid), '')
	       FROM pg_policy p)
	 || '|' || (SELECT count(*)::text || ':' || coalesce(sum(k.oid::bigint), 0)::text FROM pg_constraint k WHERE k.contype = 'f')
	 || '|' || (SELECT count(*)::text || ':' || coalesce(sum(a.attrelid::bigint * 1000 + a.attnum), 0)::text
	              FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
	             WHERE c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped)
	 || '|' || (SELECT count(*)::text || ':' || coalesce(sum(i.inhrelid::bigint + i.inhparent::bigint), 0)::text FROM pg_inherits i)
	 || '|' || (SELECT count(*)::text || ':' || coalesce(sum(c.oid::bigint), 0)::text FROM pg_class c WHERE c.relkind IN ('r', 'p'))
	 || '|' || (SELECT coalesce(string_agg(c.oid::text || ':' || c.relrowsecurity::text || ':' || c.relforcerowsecurity::text
	                    || ':' || coalesce(c.relacl::text, ''), ',' ORDER BY c.oid), '')
	              FROM pg_class c WHERE c.relkind IN ('r', 'p'))
	 || '|' || (SELECT coalesce(string_agg(a.attrelid::text || ':' || a.attnum::text || ':' || coalesce(a.attacl::text, ''), ',' ORDER BY a.attrelid, a.attnum), '')
	              FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
	             WHERE c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped AND a.attacl IS NOT NULL)
	 || '|' || (SELECT coalesce(string_agg(p.oid::text || ':' || coalesce(p.proacl::text, ''), ',' ORDER BY p.oid), '') FROM pg_proc p)
	 || '|' || (SELECT coalesce(string_agg(n.oid::text || ':' || coalesce(n.nspacl::text, ''), ',' ORDER BY n.oid), '') FROM pg_namespace n)
	 || '|' || (SELECT coalesce(string_agg(s.classoid::text || ':' || s.objoid::text || ':' || s.objsubid::text
	                    || ':' || s.provider || ':' || s.label, ',' ORDER BY s.classoid, s.objoid, s.objsubid, s.provider), '')
	              FROM pg_seclabel s)
	 || '|' || (SELECT coalesce(string_agg(m.roleid::text || ':' || m.member::text || ':' || m.grantor::text
	                    || ':' || m.admin_option::text, ',' ORDER BY m.roleid, m.member, m.grantor), '') FROM pg_auth_members m)
	)`

	// The base tables with at least one column carrying a read restriction. Their values depend on
	// data outside the row (the mask function's rule inputs), so a cached answer for them could not
	// be cleared by tracking writes to the tables they name.
	maskedTablesSQL = `SELECT DISTINCT n.nspname, c.relname
	                     FROM pg_seclabel s
	                     JOIN pg_class c ON c.oid = s.objoid
	                     JOIN pg_namespace n ON n.oid = c.relnamespace
	                    WHERE s.classoid = 'pg_class'::regclass AND s.objsubid > 0
	                      AND s.provider = 'supatype' AND s.label LIKE 'MASK READ %'`
)

// snapshot is what the database said at one moment: the base tables with their columns and foreign
// keys, and for each table the tables its row policies read, followed through the policies of those
// tables in turn.
type snapshot struct {
	known       map[string]bool
	columns     map[string]map[string]bool
	related     map[string]map[string]bool
	reads       map[string][]string
	everything  map[string]bool
	masked      map[string]bool
	fingerprint string
}

// Policies is the server's view of which tables a read of a table also depends on. It is read on every
// cacheable request and replaced whole by Refresh, never edited, so a request sees one consistent
// picture. Refreshes run one at a time, and each reads the catalogue afresh while holding its turn, so
// the snapshot in place is always from the latest read to finish.
type Policies struct {
	snap atomic.Pointer[snapshot]
	mu   sync.Mutex
}

// Loaded reports whether a refresh has ever succeeded.
func (p *Policies) Loaded() bool { return p.snap.Load() != nil }

// Refresh reads the catalogue and replaces the snapshot. On an error the previous snapshot stays.
func (p *Policies) Refresh(ctx context.Context, q Querier) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	q, finish, err := readOnlySnapshot(ctx, q)
	if err != nil {
		return err
	}
	defer finish()
	s, err := readSnapshot(ctx, q)
	if err != nil {
		return err
	}
	p.snap.Store(s)
	return nil
}

// Changed reports whether the catalogue differs from what the snapshot was built from. With no
// snapshot yet it does.
func (p *Policies) Changed(ctx context.Context, q Querier) (bool, error) {
	s := p.snap.Load()
	if s == nil {
		return true, nil
	}
	fp, err := readFingerprint(ctx, q)
	if err != nil {
		return false, err
	}
	return fp != s.fingerprint, nil
}

// readOnlySnapshot opens one repeatable-read, read-only transaction when the querier can, so the
// queries of a snapshot agree with each other. finish ends it.
func readOnlySnapshot(ctx context.Context, q Querier) (Querier, func(), error) {
	b, ok := q.(txBeginner)
	if !ok {
		return q, func() {}, nil
	}
	tx, err := b.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, nil, fmt.Errorf("starting a snapshot: %w", err)
	}
	return tx, func() { _ = tx.Rollback(context.Background()) }, nil
}

func readSnapshot(ctx context.Context, q Querier) (*snapshot, error) {
	fp, err := readFingerprint(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("fingerprinting the catalogue: %w", err)
	}
	known, err := readBaseTables(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("reading base tables: %w", err)
	}
	s := &snapshot{known: known, fingerprint: fp}
	if s.columns, err = readColumns(ctx, q); err != nil {
		return nil, fmt.Errorf("reading columns: %w", err)
	}
	if s.related, err = readForeignKeys(ctx, q); err != nil {
		return nil, fmt.Errorf("reading foreign keys: %w", err)
	}
	direct := map[string]map[string]bool{}
	everything := map[string]bool{}
	if err := readPolicyRelations(ctx, q, direct, everything); err != nil {
		return nil, fmt.Errorf("reading what row policies read: %w", err)
	}
	if err := readPolicyCalls(ctx, q, everything); err != nil {
		return nil, fmt.Errorf("reading what row policies call: %w", err)
	}
	if s.masked, err = readMaskedTables(ctx, q); err != nil {
		return nil, fmt.Errorf("reading masked tables: %w", err)
	}
	s.reads, s.everything = closeOver(known, direct, everything)
	return s, nil
}

func readFingerprint(ctx context.Context, q Querier) (string, error) {
	var fp string
	err := scanRows(ctx, q, fingerprintSQL, 1, func(c []string) { fp = c[0] })
	return fp, err
}

func readBaseTables(ctx context.Context, q Querier) (map[string]bool, error) {
	known := map[string]bool{}
	err := scanRows(ctx, q, baseTablesSQL, 2, func(c []string) { known[Key(c[0], c[1])] = true })
	return known, err
}

func readColumns(ctx context.Context, q Querier) (map[string]map[string]bool, error) {
	cols := map[string]map[string]bool{}
	err := scanRows(ctx, q, columnsSQL, 3, func(c []string) { addPair(cols, Key(c[0], c[1]), c[2]) })
	return cols, err
}

// readForeignKeys returns, for each table, the tables it shares a foreign key with in either direction.
func readForeignKeys(ctx context.Context, q Querier) (map[string]map[string]bool, error) {
	related := map[string]map[string]bool{}
	err := scanRows(ctx, q, foreignKeysSQL, 4, func(c []string) {
		a, b := Key(c[0], c[1]), Key(c[2], c[3])
		addPair(related, a, b)
		addPair(related, b, a)
	})
	return related, err
}

func addPair(m map[string]map[string]bool, k, v string) {
	if m[k] == nil {
		m[k] = map[string]bool{}
	}
	m[k][v] = true
}

func readPolicyRelations(ctx context.Context, q Querier, direct map[string]map[string]bool, everything map[string]bool) error {
	return scanRows(ctx, q, policyRelationsSQL, 5, func(c []string) {
		owner, target := Key(c[0], c[1]), Key(c[2], c[3])
		switch c[4] {
		case "r", "p":
			addPair(direct, owner, target)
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

func readMaskedTables(ctx context.Context, q Querier) (map[string]bool, error) {
	masked := map[string]bool{}
	err := scanRows(ctx, q, maskedTablesSQL, 2, func(c []string) { masked[Key(c[0], c[1])] = true })
	return masked, err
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
// that depends on everything depends on everything, and so does a policy that reads a table the feed
// does not name (an inheritance parent, a catalogue table).
func closeOver(known map[string]bool, direct map[string]map[string]bool, everything map[string]bool) (reads map[string][]string, all map[string]bool) {
	reads, all = map[string][]string{}, map[string]bool{}
	for table := range known {
		seen := map[string]bool{}
		if walk(table, known, direct, everything, seen) {
			all[table] = true
			continue
		}
		delete(seen, table)
		if len(seen) > 0 {
			reads[table] = SortedKeys(seen)
		}
	}
	return reads, all
}

// walk collects every table reachable from table into seen, and reports whether any of them depends
// on everything.
func walk(table string, known map[string]bool, direct map[string]map[string]bool, everything map[string]bool, seen map[string]bool) bool {
	if seen[table] {
		return false
	}
	seen[table] = true
	all := everything[table] || !known[table]
	for next := range direct[table] {
		if walk(next, known, direct, everything, seen) {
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
	return s.resolve(tables)
}

func (s *snapshot) resolve(tables []string) (keys []string, everything, ok bool) {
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

// Check is Resolve for a whole request, and also refuses what the request leaves unaccounted for: an
// embed with no direct foreign key to the table it is under (PostgREST may join through a junction
// table select= never names), a name that is not a column of its table (a computed field), and a
// table with a restricted column whose masked values depend on rows outside this picture.
func (p *Policies) Check(schema string, r Read) (keys []string, everything bool, reason string) {
	s := p.snap.Load()
	if s == nil {
		return nil, false, ReasonUnknownTable
	}
	return s.check(schema, r)
}

func (s *snapshot) check(schema string, r Read) (keys []string, everything bool, reason string) {
	names := make([]string, 0, len(r.Embeds)+1)
	for _, t := range r.tables() {
		names = append(names, Key(schema, t))
	}
	keys, everything, ok := s.resolve(names)
	if !ok {
		return nil, false, ReasonUnknownTable
	}
	for _, key := range keys {
		if s.masked[key] {
			return nil, false, ReasonRestrictedField
		}
	}
	if !s.relationshipsDirect(schema, r) {
		return nil, false, ReasonUnresolvedRelationship
	}
	for _, c := range r.Columns {
		if !s.columns[Key(schema, c.Table)][c.Name] {
			return nil, false, ReasonUnknownColumn
		}
	}
	return keys, everything, ""
}

// relationshipsDirect reports whether every embed follows a foreign key between it and its parent, with
// no hint pointing at another table (which would route the join through it).
func (s *snapshot) relationshipsDirect(schema string, r Read) bool {
	for _, e := range r.Embeds {
		if !s.related[Key(schema, e.Parent)][Key(schema, e.Table)] {
			return false
		}
		for _, h := range e.Hints {
			if h != "inner" && h != "left" && s.known[Key(schema, strings.TrimSpace(h))] {
				return false
			}
		}
	}
	return true
}
