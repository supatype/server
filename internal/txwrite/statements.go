package txwrite

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The SQL of the write path. Every identifier is a key of Table.Columns put through
// pgx.Identifier.Sanitize, every value is a bind parameter, and a type is the catalog's own
// format_type text. Nothing the caller or a hook sent is ever spliced into a statement.

const (
	// extraPrefix starts the aliases of the columns a write reads back beyond the exposed fields.
	extraPrefix = "__st_"
	extraOK     = extraPrefix + "ok"
	extraKey    = extraPrefix + "k_"
	extraRef    = extraPrefix + "r_"
)

func ident(name string) string { return pgx.Identifier{name}.Sanitize() }

func identList(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = ident(n)
	}
	return strings.Join(out, ", ")
}

// returningList is the exposed fields, then, aliased so they cannot clash with one, the primary key
// when an after hook needs it and the columns a later step refers to.
func returningList(t Table, withKey bool, refs []string) string {
	parts := make([]string, 0, len(t.Returning)+len(t.Key)+len(refs)+1)
	for _, c := range t.Returning {
		parts = append(parts, ident(c))
	}
	parts = append(parts, "true AS "+ident(extraOK))
	if withKey {
		for _, c := range t.Key {
			parts = append(parts, ident(c)+" AS "+ident(extraKey+c))
		}
	}
	for _, c := range refs {
		parts = append(parts, ident(c)+" AS "+ident(extraRef+c))
	}
	return strings.Join(parts, ", ")
}

// asJSON wraps a data-modifying or selecting statement so its one row comes back as jsonb text,
// which keeps every digit of a bigint or numeric as the database wrote it.
func asJSON(core string) string {
	return "WITH w AS (" + core + ") SELECT pg_catalog.to_jsonb(w)::text FROM w"
}

// insertSQL inserts the row $1 names, taking only the columns cols from it, so a column the row did
// not name takes its default.
func insertSQL(t Table, cols []string, returning string) string {
	q := t.qualified()
	if len(cols) == 0 {
		return asJSON("INSERT INTO " + q + " DEFAULT VALUES RETURNING " + returning)
	}
	list := identList(cols)
	return asJSON(fmt.Sprintf("INSERT INTO %s (%s) SELECT %s FROM pg_catalog.jsonb_populate_record(NULL::%s, $1::jsonb) RETURNING %s",
		q, list, list, q, returning))
}

// matchWhere is WHERE col = $n::text::type for each matched column, in a fixed order, with the
// arguments that go after $1.
func matchWhere(t Table, match map[string]string, first int) (string, []any) {
	names := make([]string, 0, len(match))
	for n := range match {
		names = append(names, n)
	}
	slices.Sort(names)
	terms := make([]string, len(names))
	args := make([]any, len(names))
	for i, n := range names {
		terms[i] = fmt.Sprintf("%s = $%d::text::%s", ident(n), first+i, t.Columns[n])
		args[i] = match[n]
	}
	return " WHERE " + strings.Join(terms, " AND "), args
}

// updateSQL changes the columns cols of the row named by match to what payload holds, and returns the
// statement with its arguments. With no columns there is nothing to change, so it reads the row back and
// the payload is not an argument at all (a parameter no statement uses cannot be typed).
func updateSQL(t Table, cols []string, match map[string]string, returning, payload string) (string, []any) {
	q := t.qualified()
	if len(cols) == 0 {
		where, args := matchWhere(t, match, 1)
		return asJSON("SELECT " + returning + " FROM " + q + where), args
	}
	where, args := matchWhere(t, match, 2)
	list := identList(cols)
	return asJSON(fmt.Sprintf("UPDATE %s SET (%s) = (SELECT %s FROM pg_catalog.jsonb_populate_record(NULL::%s, $1::jsonb))%s RETURNING %s",
		q, list, list, q, where, returning)), append([]any{payload}, args...)
}

// keysSQL selects the upsert keys among the canonical key texts bound as $1.
func keysSQL(t Table, tail string) string {
	k := ident(t.UpsertKey)
	return fmt.Sprintf("SELECT %s::text FROM %s WHERE %s = ANY($1::text[]::%s[])%s", k, t.qualified(), k, t.Columns[t.UpsertKey], tail)
}

// classifySQL reads which of the keys exist, as the caller sees them. A plain SELECT, so the table's
// UPDATE policy does not hide a row the caller may read (design finding 3).
func classifySQL(t Table) string { return keysSQL(t, "") }

// lockSQL locks the rows the keys name, in key order so two calls over the same keys cannot deadlock.
func lockSQL(t Table) string {
	return keysSQL(t, " ORDER BY "+ident(t.UpsertKey)+" FOR UPDATE")
}

// canonSQL turns each key text into the text Postgres prints for the typed value, and counts how many
// of the call's keys are equal to it as Postgres compares them (so a uuid in two cases is a duplicate).
func canonSQL(t Table) string {
	typ := t.Columns[t.UpsertKey]
	return fmt.Sprintf("SELECT u.i::int, u.x::%[1]s::text, count(*) OVER (PARTITION BY u.x::%[1]s)::int "+
		"FROM unnest($1::text[]) WITH ORDINALITY AS u(x, i) ORDER BY u.i", typ)
}

// probeSQL checks one key text on its own, to find the one the database refuses.
func probeSQL(t Table) string {
	return fmt.Sprintf("SELECT $1::text::%s IS NULL", t.Columns[t.UpsertKey])
}

const catalogColumnsSQL = `SELECT a.attname::text, pg_catalog.format_type(a.atttypid, a.atttypmod)
  FROM pg_catalog.pg_attribute a
 WHERE a.attrelid = $1::text::regclass AND a.attnum > 0 AND NOT a.attisdropped`

// catalogColumnsAllSQL is catalogColumnsSQL for many tables at once, with the position of each in $1.
const catalogColumnsAllSQL = `SELECT t.i::int, a.attname::text, pg_catalog.format_type(a.atttypid, a.atttypmod)
  FROM unnest($1::text[]) WITH ORDINALITY AS t(rel, i)
  JOIN pg_catalog.pg_attribute a ON a.attrelid = t.rel::regclass AND a.attnum > 0 AND NOT a.attisdropped`

// catalogUniqueSQL names the unique indexes that cover only the upsert key, so a unique violation on
// one of them is told apart from one on another constraint. A violation reports the index's name.
const catalogUniqueSQL = `SELECT c.relname::text
  FROM pg_catalog.pg_index i
  JOIN pg_catalog.pg_class c ON c.oid = i.indexrelid
  JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attname = $2
 WHERE i.indrelid = $1::text::regclass AND i.indisunique AND i.indnatts = 1 AND i.indkey[0] = a.attnum`

// deleteSQL removes the row named by match and gives back what the write path reads back of any
// written row.
func deleteSQL(t Table, match map[string]string, returning string) (string, []any) {
	where, args := matchWhere(t, match, 1)
	return asJSON("DELETE FROM " + t.qualified() + where + " RETURNING " + returning), args
}

// visibleSQL is a plain read of the rows match names, as the caller sees them. It is how a write that
// found nothing tells a row the caller cannot see from one it can see but not change (design finding 3).
func visibleSQL(t Table, match map[string]string) (string, []any) {
	where, args := matchWhere(t, match, 1)
	return "SELECT 1 FROM " + t.qualified() + where, args
}

// lockRowSQL locks the rows match names as the caller, so the table's UPDATE policy decides.
func lockRowSQL(t Table, match map[string]string) (string, []any) {
	sql, args := visibleSQL(t, match)
	return sql + " FOR UPDATE", args
}
