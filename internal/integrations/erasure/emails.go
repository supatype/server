package erasure

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// sentEmails is where the emails a record change sent are kept, with the recipient and the values
// written in them (see internal/emailoutbox). It is there only once a project declares an email.
var sentEmails = qualify("email", "deliveries")

// emailKeySQL is the primary key columns of a table, or none when the project keeps no sent emails. A
// table with no primary key has none either, and its emails do not say which record they are about.
const emailKeySQL = `SELECT CASE WHEN to_regclass($1) IS NULL THEN '{}'::text[] ELSE ARRAY(
	SELECT a.attname::text FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
	WHERE i.indrelid = to_regclass($2) AND i.indisprimary) END`

// eraseEmails deletes the emails about the records of table that where picks, before the records
// themselves change. where names the record's columns through the alias r. An email holds its
// record's primary key, so it is found by that and not by the address it went to.
func (e *Eraser) eraseEmails(ctx context.Context, tx pgx.Tx, table, where string, args ...any) error {
	var key []string
	if err := tx.QueryRow(ctx, emailKeySQL, sentEmails, qualify(e.schema, table)).Scan(&key); err != nil {
		return fmt.Errorf("look up sent emails: %w", err)
	}
	if len(key) == 0 {
		return nil
	}
	args = append(args, table)
	sql := fmt.Sprintf("DELETE FROM %s d USING %s r WHERE %s AND d.table_name = $%d", sentEmails, qualify(e.schema, table), where, len(args))
	for _, column := range key {
		args = append(args, column)
		// As text on both sides: the change log and to_jsonb write a timestamp differently.
		sql += fmt.Sprintf(" AND d.record->>$%d::text = r.%s::text", len(args), pgx.Identifier{column}.Sanitize())
	}
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return fmt.Errorf("delete sent emails: %w", err)
	}
	return nil
}

// subjectWhere picks one subject's rows: those whose match column equals the subject and, when the
// table names a tenant column, whose tenant equals tenant. alias goes before each column.
func subjectWhere(alias, match, tenantColumn, tenant, subject string) (string, []any) {
	where, args := alias+pgx.Identifier{match}.Sanitize()+"::text = $1", []any{subject}
	if tenantColumn != "" {
		where, args = where+" AND "+alias+pgx.Identifier{tenantColumn}.Sanitize()+" = $2", append(args, tenant)
	}
	return where, args
}
