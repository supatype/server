package txwrite

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"
)

// Table is the table a step writes, resolved by the gateway from the manifest and the catalog and
// never from the request.
type Table struct {
	Schema, Name string
	// Key is the primary key, for the after-hook read back.
	Key []string
	// UpsertKey is the unique field a bulk upsert matches on. Phase 3 only.
	UpsertKey string
	// Columns maps every column to its format_type. Upsert fills it from the catalog when nil, so a
	// push that alters the table is seen by the next call. Column names only ever reach SQL as keys of
	// this map, through pgx.Identifier.Sanitize.
	Columns map[string]string
	// Returning is the exposed fields: what a written row is read back as, masked as on REST.
	Returning []string
}

func (t Table) qualified() string {
	if t.Schema == "" {
		return pgx.Identifier{t.Name}.Sanitize()
	}
	return pgx.Identifier{t.Schema, t.Name}.Sanitize()
}

// path is request.path as PostgREST sees it for a write to the table.
func (t Table) path() string { return "/" + t.Name }

// Op is the write a step performs. A delete names its rows by Match and writes no fields.
type Op string

const (
	OpInsert Op = "insert"
	OpUpdate Op = "update"
	OpDelete Op = "delete"
)

// Row is one row a step writes.
type Row struct {
	// Index is the position in the caller's request, for answers.
	Index int
	// Key is the canonical text of the key, to blame a record in an error.
	Key string
	// Path names the row in the caller's request (for example "fields.create[2]"), and is copied into
	// every Error raised for the row so the caller can tell which one failed. Key serves bulk, which
	// names a record by its upsert key.
	Path string
	// Fields is what is written. A delete has none.
	Fields map[string]json.RawMessage
	// Match names the row an update or delete changes: column to canonical text.
	Match map[string]string
	// From fills a field from an earlier step's written row (phase 4: a child's foreign key from its
	// parent's id). The value is read from the row as the database returned it.
	From map[string]Ref
	// Pinned names columns of the row a hook may not move: column to canonical text of the value the
	// caller's request fixes. A child's foreign key on an update path (where it is written into Fields
	// on an insert and only named in Match on an update) is the parent the caller named, so a hook that
	// changes, adds another value for, or drops it would write the child under another parent.
	Pinned map[string]string
	// rawKey is the upsert key as the caller wrote it, for telling a hook that changed it from one that
	// only repeated it.
	rawKey string
}

// Ref names a column of a row an earlier step wrote.
type Ref struct {
	Step   int
	Row    int
	Column string
}

// Step is one table's rows and what is done to them.
type Step struct {
	Table Table
	Op    Op
	Rows  []Row
}

// Plan is an ordered list of steps run as one transaction. A step whose rows have no From runs its
// validators and hooks before the transaction; one with From runs them inside it, once the rows it
// refers to exist.
type Plan struct {
	Steps []Step
	// Guard runs first inside the transaction, on its own connection state, and ends the call with its
	// error. A bulk upsert uses it to re-check under lock what it classified outside.
	Guard func(ctx context.Context, tx pgx.Tx) error
	// Settings are transaction-local settings (set_config(name, value, true)) put in place right after BEGIN,
	// before the guard and the first write, so a trigger can read them.
	Settings []Setting
}

// Setting is one transaction-local setting a plan asks for.
type Setting struct{ Name, Value string }

// Written is one row a step wrote, as the database returned it.
type Written struct {
	Step, Index int
	Record      json.RawMessage // masked, as RETURNING gave it
}

// hasFrom reports whether any row of the step takes a value from an earlier one.
func (s Step) hasFrom() bool {
	for _, r := range s.Rows {
		if len(r.From) > 0 {
			return true
		}
	}
	return false
}

// validate refuses a plan that could not run, before anything is sent.
func (p Plan) validate() error {
	if len(p.Steps) == 0 {
		return errInvalidInput("the plan has no steps")
	}
	for i, s := range p.Steps {
		if len(s.Rows) == 0 || len(s.Table.Columns) == 0 || s.Table.Name == "" {
			return errInvalidInput(fmt.Sprintf("step %d has no rows or no table", i))
		}
		if _, known := opKinds[s.Op]; !known {
			return errInvalidInput(fmt.Sprintf("step %d has an unknown operation", i))
		}
		for _, r := range s.Rows {
			if err := p.validateRow(i, s, r); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p Plan) validateRow(i int, s Step, r Row) error {
	for name := range r.Fields {
		if _, ok := s.Table.Columns[name]; !ok {
			return errInvalidInput(fmt.Sprintf("step %d names a column the table does not have", i))
		}
	}
	for name := range r.Match {
		if _, ok := s.Table.Columns[name]; !ok {
			return errInvalidInput(fmt.Sprintf("step %d matches on a column the table does not have", i))
		}
	}
	if s.Op != OpInsert && len(r.Match) == 0 {
		return errInvalidInput(fmt.Sprintf("step %d changes a row it does not name", i))
	}
	if s.Op == OpDelete && (len(r.Fields) > 0 || len(r.From) > 0) {
		return errInvalidInput(fmt.Sprintf("step %d deletes a row and gives it fields", i))
	}
	for name, ref := range r.From {
		if _, ok := s.Table.Columns[name]; !ok || ref.Step < 0 || ref.Step >= i || ref.Row < 0 || ref.Row >= len(p.Steps[ref.Step].Rows) {
			return errInvalidInput(fmt.Sprintf("step %d has a reference that does not point at an earlier row", i))
		}
	}
	return nil
}

// columnNames returns the sorted keys of fields, so statements are built in a fixed order.
func columnNames(fields map[string]json.RawMessage) []string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// bearerRequest is the request hooks are called with when the caller supplied none: bare, aimed at
// the table, with the call's context.
func bearerRequest(ctx context.Context, id Identity, method, path string) *http.Request {
	if id.Request == nil {
		// The method and path are constants of this package and always parse.
		req, _ := http.NewRequestWithContext(ctx, method, path, nil)
		return req
	}
	req := id.Request.Clone(ctx)
	req.Method = method
	req.URL.Path, req.URL.RawPath = path, ""
	return req
}
