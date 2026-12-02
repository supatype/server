package txwrite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// UpsertMaxRecords is the most records one bulk call takes (spec 8.1).
const UpsertMaxRecords = 50

// The outcome of one record of an upsert.
const (
	OutcomeCreated = "created"
	OutcomeUpdated = "updated"
)

// UpsertCall is one bulk upsert.
type UpsertCall struct {
	Identity Identity
	Table    Table
	// Records are already checked by the gateway's body rules: 1 to UpsertMaxRecords, every key
	// writable and every record carrying the upsert key.
	Records []map[string]json.RawMessage
}

// UpsertResult is what became of one record, in request order.
type UpsertResult struct {
	Key     string // canonical text of the upsert key
	Outcome string
	Record  json.RawMessage // masked, as RETURNING gave it
}

// upsertPrep is what the classify transaction learned.
type upsertPrep struct {
	table Table
	raw   []string        // each record's key as written
	canon []string        // each record's key as Postgres prints it
	seen  map[string]bool // canonical keys that exist, as the caller can see them
	own   map[string]bool // unique indexes covering only the upsert key
}

// Upsert creates or updates 1 to 50 records matched by Table.UpsertKey, all or none (design 3.2).
//
// It classifies with a plain SELECT (never FOR UPDATE: that would apply the UPDATE policy to a read and
// turn a 403 into a 409), runs validators and before hooks through Run before the write transaction,
// and in that transaction locks the keys and fails 409 changed when any record's classification no
// longer holds. A record the caller can read but whose update the lock hides is 403 forbidden.
func (e *Executor) Upsert(ctx context.Context, call UpsertCall) ([]UpsertResult, error) {
	if err := e.Available(); err != nil {
		return nil, err
	}
	raw, err := upsertKeys(call)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, e.cfg.Budget.Total)
	defer cancel()

	prep, err := e.classify(ctx, call, raw)
	if err != nil {
		return nil, err
	}
	plan, outcomes := prep.plan(call)
	written, err := e.run(ctx, call.Identity, plan, prep.own)
	if err != nil {
		return nil, err
	}
	return prep.results(written, outcomes)
}

// upsertKeys checks the call's shape and returns each record's key as written. A key that is not a
// plain value, or that two records share as written, is refused before any SQL.
func upsertKeys(call UpsertCall) ([]string, error) {
	n := len(call.Records)
	if n == 0 || n > UpsertMaxRecords || call.Table.UpsertKey == "" {
		return nil, errInvalidInput(fmt.Sprintf("a bulk call takes 1 to %d records and a table with an upsert key", UpsertMaxRecords))
	}
	raw := make([]string, n)
	seen := make(map[string]bool, n)
	for i, rec := range call.Records {
		text, ok := jsonText(rec[call.Table.UpsertKey])
		if !ok || text == "" {
			return nil, errInvalidInput(fmt.Sprintf("records[%d] has no usable %s", i, call.Table.UpsertKey))
		}
		if seen[text] {
			return nil, duplicateKey(text)
		}
		seen[text], raw[i] = true, text
	}
	return raw, nil
}

func duplicateKey(key string) *Error {
	return &Error{Status: http.StatusBadRequest, Code: CodeDuplicateKey, Key: key}
}

// classify is the one read-only transaction before the write: the catalog's view of the table, the
// keys as Postgres compares them, and which of them exist.
func (e *Executor) classify(ctx context.Context, call UpsertCall, raw []string) (*upsertPrep, error) {
	tx, err := e.Begin(ctx, call.Identity, BeginOptions{ReadOnly: true, Method: http.MethodGet, Path: call.Table.path()})
	if err != nil {
		return nil, e.mapErr(err, "", nil)
	}
	defer tx.Close()

	prep := &upsertPrep{table: call.Table, raw: raw}
	if err := prep.readCatalog(ctx, tx.Pgx()); err != nil {
		return nil, e.mapErr(err, "", nil)
	}
	if prep.canon, err = canonicalKeys(ctx, tx.Pgx(), prep.table, raw); err != nil {
		return nil, e.mapErr(err, "", nil)
	}
	if prep.seen, err = existingKeys(ctx, tx.Pgx(), classifySQL(prep.table), prep.canon); err != nil {
		return nil, e.mapErr(err, "", nil)
	}
	return prep, nil
}

// readCatalog fills in the table's columns when the caller gave none, and reads the unique indexes
// that cover only the upsert key.
func (p *upsertPrep) readCatalog(ctx context.Context, tx pgx.Tx) error {
	if p.table.Columns == nil {
		cols, err := catalogColumns(ctx, tx, p.table)
		if err != nil {
			return err
		}
		p.table.Columns = cols
	}
	if _, ok := p.table.Columns[p.table.UpsertKey]; !ok {
		return errInvalidInput("the upsert key is not a column of the table")
	}
	own, err := catalogUnique(ctx, tx, p.table)
	p.own = own
	return err
}

// columnType is one row of the column catalog.
type columnType struct{ Name, Type string }

func catalogColumns(ctx context.Context, tx pgx.Tx, t Table) (map[string]string, error) {
	// A failed Query is reported through the rows, so CollectRows returns it with any read error.
	rows, _ := tx.Query(ctx, catalogColumnsSQL, t.qualified())
	pairs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[columnType])
	if err != nil {
		return nil, err
	}
	cols := make(map[string]string, len(pairs))
	for _, p := range pairs {
		cols[p.Name] = p.Type
	}
	return cols, nil
}

func catalogUnique(ctx context.Context, tx pgx.Tx, t Table) (map[string]bool, error) {
	rows, _ := tx.Query(ctx, catalogUniqueSQL, t.qualified(), t.UpsertKey)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	own := make(map[string]bool, len(names))
	for _, name := range names {
		own[name] = true
	}
	return own, nil
}

// canonicalKeys is each key as Postgres prints the typed value, with a key two records share as
// Postgres compares them refused as a duplicate (a uuid in two cases, 1 and "1").
func canonicalKeys(ctx context.Context, tx pgx.Tx, t Table, raw []string) ([]string, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	canon, dup, err := queryCanon(ctx, sp, t, raw)
	if err != nil {
		_ = sp.Rollback(ctx)
		return nil, keyError(ctx, tx, t, raw, err)
	}
	if err := sp.Commit(ctx); err != nil {
		return nil, err
	}
	if dup != "" {
		return nil, duplicateKey(dup)
	}
	return canon, nil
}

// canonKey is one row of canonSQL: the key's position, its canonical text and how many keys equal it.
type canonKey struct {
	Index int
	Text  string
	Same  int
}

func queryCanon(ctx context.Context, tx pgx.Tx, t Table, raw []string) (canon []string, dup string, err error) {
	rows, _ := tx.Query(ctx, canonSQL(t), raw)
	keys, err := pgx.CollectRows(rows, pgx.RowToStructByPos[canonKey])
	if err != nil {
		return nil, "", err
	}
	for _, k := range keys {
		canon = append(canon, k.Text)
		if k.Same > 1 && dup == "" {
			dup = k.Text
		}
	}
	return canon, dup, nil
}

// keyError says which record's key the database refused. The batch could not, since the first bad
// value aborts it, so each key is tried alone under its own savepoint.
func keyError(ctx context.Context, tx pgx.Tx, t Table, raw []string, batch error) error {
	var pg *pgconn.PgError
	if !errors.As(batch, &pg) || len(pg.Code) < 2 || pg.Code[:2] != "22" {
		return batch
	}
	for i, k := range raw {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return batch
		}
		_, probe := sp.Exec(ctx, probeSQL(t), k)
		_ = sp.Rollback(ctx)
		if probe != nil {
			return errInvalidInput(fmt.Sprintf("records[%d]: %s is not a valid value", i, t.UpsertKey))
		}
	}
	return batch
}

// existingKeys is the set of canonical keys a statement over $1 returns.
func existingKeys(ctx context.Context, tx pgx.Tx, sql string, keys []string) (map[string]bool, error) {
	rows, _ := tx.Query(ctx, sql, keys)
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(found))
	for _, k := range found {
		out[k] = true
	}
	return out, nil
}

// plan sorts the records into an insert step and an update step, and says which step holds which
// outcome. An update never writes the upsert key: it only names the row.
func (p *upsertPrep) plan(call UpsertCall) (Plan, []string) {
	var inserts, updates []Row
	for i, rec := range call.Records {
		row := Row{Index: i, Key: p.canon[i], rawKey: p.raw[i], Fields: maps.Clone(rec)}
		if p.seen[p.canon[i]] {
			delete(row.Fields, p.table.UpsertKey)
			row.Match = map[string]string{p.table.UpsertKey: p.canon[i]}
			updates = append(updates, row)
			continue
		}
		inserts = append(inserts, row)
	}
	var plan Plan
	var outcomes []string
	if len(inserts) > 0 {
		plan.Steps = append(plan.Steps, Step{Table: p.table, Op: OpInsert, Rows: inserts})
		outcomes = append(outcomes, OutcomeCreated)
	}
	if len(updates) > 0 {
		plan.Steps = append(plan.Steps, Step{Table: p.table, Op: OpUpdate, Rows: updates})
		outcomes = append(outcomes, OutcomeUpdated)
	}
	plan.Guard = p.guard
	return plan, outcomes
}

// guard re-checks, under lock, what classify saw outside it.
func (p *upsertPrep) guard(ctx context.Context, tx pgx.Tx) error {
	locked, err := existingKeys(ctx, tx, lockSQL(p.table), p.canon)
	if err != nil {
		return err
	}
	var missed []string
	for _, key := range p.canon {
		switch {
		case !p.seen[key] && locked[key]:
			return changed(key)
		case p.seen[key] && !locked[key]:
			missed = append(missed, key)
		}
	}
	if len(missed) == 0 {
		return nil
	}
	return p.explainMisses(ctx, tx, missed)
}

// explainMisses tells a row the lock could not take because another session removed it (the
// classification changed: 409) from one the caller may read but not update (403).
func (p *upsertPrep) explainMisses(ctx context.Context, tx pgx.Tx, missed []string) error {
	visible, err := existingKeys(ctx, tx, classifySQL(p.table), missed)
	if err != nil {
		return err
	}
	for _, key := range missed {
		if !visible[key] {
			return changed(key)
		}
	}
	return &Error{Status: http.StatusForbidden, Code: CodeForbidden, Key: missed[0]}
}

func changed(key string) *Error {
	return &Error{Status: http.StatusConflict, Code: CodeChanged, Key: key}
}

// results puts what each step wrote back in request order.
func (p *upsertPrep) results(written []Written, outcomes []string) ([]UpsertResult, error) {
	out := make([]UpsertResult, len(p.canon))
	for _, w := range written {
		out[w.Index] = UpsertResult{Key: p.canon[w.Index], Outcome: outcomes[w.Step], Record: w.Record}
	}
	if slices.ContainsFunc(out, func(r UpsertResult) bool { return r.Outcome == "" }) {
		return nil, &Error{Status: http.StatusInternalServerError, Code: CodeInternal}
	}
	return out, nil
}
