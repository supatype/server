// Package erasure blanks or deletes the personal data a model's manifest entry names, for one
// subject or for a whole tenant. It serves the two service role routes (POST /erasure/v1/subject and
// /tenant) and the erasure topics of an integration definition (HandleTopic), both through the same
// code.
//
// The manifest's erasure map is the whole of what may be touched: a column it does not list is never
// written. Each model is changed in its own transaction and every operation is idempotent, so a
// failure half way is repaired by calling again. Counts are reported and logged; a value (a subject,
// an email, a tenant) never is.
package erasure

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// DB is what an Eraser needs of the database: a transaction. *pgxpool.Pool satisfies it.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// ErrUnavailable means there is no database to erase from yet.
var ErrUnavailable = errors.New("erasure: the database is not available")

// ErrInvalid marks a request or an event the eraser cannot act on, as opposed to a failure.
var ErrInvalid = errors.New("erasure: invalid request")

// TableCount is how many rows one table gave up.
type TableCount struct {
	Table string `json:"table"`
	Rows  int64  `json:"rows"`
}

// Report is what an erase did, in counts only.
type Report struct {
	Tables []TableCount `json:"tables"`
	// Events is how many stored events of the tenant were deleted (tenant erase with an integration).
	Events int64 `json:"events"`
	// Connection is true when the tenant's stored connection was deleted.
	Connection bool `json:"connection"`
}

// Eraser runs erasures against the model tables named by the manifest.
type Eraser struct {
	db     DB
	set    func() *spec.Set
	schema string
	log    *logrus.Entry
}

// New builds an Eraser. set returns the validated manifest and is read at the start of every call.
// schema is the Postgres schema the model tables live in. A nil db is allowed: every call then
// answers ErrUnavailable, which the routes turn into 503.
func New(db DB, set func() *spec.Set, schema string) *Eraser {
	schema = strings.TrimSpace(schema)
	if schema == "" {
		schema = "public"
	}
	return &Eraser{db: db, set: set, schema: schema, log: logrus.WithField("component", "integrations.erasure")}
}

// Subject blanks the personal columns of every row, in every table whose erasure names a subject
// column, whose subject equals subject (and whose tenant equals tenant, for a table that names a
// tenant column). A table that names no personal column is left alone.
func (e *Eraser) Subject(ctx context.Context, tenant, subject string) (Report, error) {
	return e.blankMatching(ctx, "subject", tenant, subject, func(x spec.Erasure) string { return x.Subject })
}

// SubjectFallback is Subject for an event that names no subject but carries a value of the
// subjectFallback column (for example an email). It blanks the personal columns of every row, in
// every table whose erasure names a subjectFallback column, where that column equals value (and the
// tenant equals tenant, for a table that names a tenant column). A table with no subjectFallback is
// left alone.
func (e *Eraser) SubjectFallback(ctx context.Context, tenant, value string) (Report, error) {
	return e.blankMatching(ctx, "subject_fallback", tenant, value, func(x spec.Erasure) string { return x.SubjectFallback })
}

// blankMatching blanks the personal columns of the rows whose column (the one matchColumn names for
// each table, skipping tables where it is empty) equals value.
func (e *Eraser) blankMatching(ctx context.Context, op, tenant, value string, matchColumn func(spec.Erasure) string) (Report, error) {
	rep := Report{Tables: []TableCount{}}
	if e.db == nil {
		return rep, ErrUnavailable
	}
	if value == "" {
		return rep, fmt.Errorf("%w: the subject is empty", ErrInvalid)
	}
	rules := e.rules(func(x spec.Erasure) bool { return matchColumn(x) != "" && len(x.Personal) > 0 })
	for _, table := range sortedTables(rules) {
		n, err := e.inTx(ctx, func(tx pgx.Tx) (int64, error) {
			return e.blank(ctx, tx, table, rules[table], matchColumn(rules[table]), tenant, value)
		})
		if err != nil {
			return rep, fmt.Errorf("erasure: table %s: %w", table, err)
		}
		rep.Tables = append(rep.Tables, TableCount{Table: table, Rows: n})
	}
	e.logReport(op, rep)
	return rep, nil
}

// Tenant deletes every row of the tenant from every table whose erasure names a tenant column,
// children before parents (read from the foreign keys at call time). When integration is not empty
// it also deletes that tenant's stored events and sync state and its connection.
func (e *Eraser) Tenant(ctx context.Context, tenant, integration string) (Report, error) {
	rep := Report{Tables: []TableCount{}}
	if e.db == nil {
		return rep, ErrUnavailable
	}
	if tenant == "" {
		return rep, fmt.Errorf("%w: the tenant is empty", ErrInvalid)
	}
	rules := e.rules(func(x spec.Erasure) bool { return x.Tenant != "" })
	order, err := e.deleteOrder(ctx, sortedTables(rules))
	if err != nil {
		return rep, err
	}
	for _, table := range order {
		n, err := e.inTx(ctx, func(tx pgx.Tx) (int64, error) {
			return e.deleteTenantRows(ctx, tx, table, rules[table].Tenant, tenant)
		})
		if err != nil {
			return rep, fmt.Errorf("erasure: table %s: %w", table, err)
		}
		rep.Tables = append(rep.Tables, TableCount{Table: table, Rows: n})
	}
	if integration != "" {
		if err := e.eraseIntegrationRows(ctx, &rep, integration, tenant); err != nil {
			return rep, err
		}
	}
	e.logReport("tenant", rep)
	return rep, nil
}

// rules returns the manifest's erasure entries that pass keep, by table.
func (e *Eraser) rules(keep func(spec.Erasure) bool) map[string]spec.Erasure {
	out := map[string]spec.Erasure{}
	if e.set == nil {
		return out
	}
	set := e.set()
	if set == nil {
		return out
	}
	for table, rule := range set.Erasure {
		if keep(rule) {
			out[table] = rule
		}
	}
	return out
}

func sortedTables(rules map[string]spec.Erasure) []string {
	names := make([]string, 0, len(rules))
	for name := range rules {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// inTx runs work in one transaction: it commits when work succeeds and rolls back when it fails.
func (e *Eraser) inTx(ctx context.Context, work func(pgx.Tx) (int64, error)) (int64, error) {
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	n, err := work(tx)
	if err != nil {
		_ = tx.Rollback(ctx)
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return n, nil
}

// qualify is the quoted schema.table name, safe to put in a statement.
func qualify(schema, table string) string {
	return pgx.Identifier{schema, table}.Sanitize()
}

// deleteTenantRows deletes the tenant's rows of one table.
func (e *Eraser) deleteTenantRows(ctx context.Context, tx pgx.Tx, table, tenantColumn, tenant string) (int64, error) {
	if err := e.eraseEmails(ctx, tx, table, "r."+pgx.Identifier{tenantColumn}.Sanitize()+" = $1", tenant); err != nil {
		return 0, err
	}
	sql := "DELETE FROM " + qualify(e.schema, table) + " WHERE " + pgx.Identifier{tenantColumn}.Sanitize() + " = $1"
	tag, err := tx.Exec(ctx, sql, tenant)
	if err != nil {
		return 0, fmt.Errorf("delete: %w", err)
	}
	return tag.RowsAffected(), nil
}

// logReport writes the counts of an erase, never a value.
func (e *Eraser) logReport(op string, rep Report) {
	var total int64
	parts := make([]string, 0, len(rep.Tables))
	for _, t := range rep.Tables {
		total += t.Rows
		parts = append(parts, fmt.Sprintf("%s=%d", t.Table, t.Rows))
	}
	e.log.WithFields(logrus.Fields{
		"op":         op,
		"rows":       total,
		"tables":     strings.Join(parts, ","),
		"events":     rep.Events,
		"connection": rep.Connection,
	}).Info("erasure done")
}

// eraseIntegrationRows deletes the tenant's events, sync state and connection, in one transaction.
// A table that does not exist yet (its migration has not landed on this server) is skipped.
func (e *Eraser) eraseIntegrationRows(ctx context.Context, rep *Report, integration, tenant string) error {
	var events int64
	var connection bool
	_, err := e.inTx(ctx, func(tx pgx.Tx) (int64, error) {
		var err error
		if events, err = deleteIfPresent(ctx, tx, "events", "integration = $1 AND tenant = $2", integration, tenant); err != nil {
			return 0, err
		}
		if _, err = deleteIfPresent(ctx, tx, "sweep_seen", "run_id IN (SELECT run_id FROM "+syncStateTable+
			" WHERE integration = $1 AND tenant = $2 AND run_id IS NOT NULL)", integration, tenant); err != nil {
			return 0, err
		}
		if _, err = deleteIfPresent(ctx, tx, "sync_state", "integration = $1 AND tenant = $2", integration, tenant); err != nil {
			return 0, err
		}
		gone, err := deleteIfPresent(ctx, tx, "connections", "integration = $1 AND tenant = $2", integration, tenant)
		connection = gone > 0
		return gone, err
	})
	if err != nil {
		return fmt.Errorf("erasure: integration rows: %w", err)
	}
	rep.Events = events
	rep.Connection = connection
	return nil
}

var syncStateTable = qualify(store.Schema, "sync_state")

// deleteIfPresent deletes from one table of the integrations schema, and counts nothing when the
// table is not there.
func deleteIfPresent(ctx context.Context, tx pgx.Tx, table, where string, args ...any) (int64, error) {
	ok, err := tableExists(ctx, tx, table)
	if err != nil || !ok {
		return 0, err
	}
	tag, err := tx.Exec(ctx, "DELETE FROM "+qualify(store.Schema, table)+" WHERE "+where, args...)
	if err != nil {
		return 0, fmt.Errorf("delete from %s: %w", table, err)
	}
	return tag.RowsAffected(), nil
}

// tableExists reports whether a table of the integrations schema exists.
func tableExists(ctx context.Context, tx pgx.Tx, table string) (bool, error) {
	var ok bool
	name := qualify(store.Schema, table)
	if err := tx.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", name).Scan(&ok); err != nil {
		return false, fmt.Errorf("look up %s: %w", table, err)
	}
	return ok, nil
}
