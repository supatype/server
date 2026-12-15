// Package serverdb runs the server's own migrations for schemas the server uses but does not own.
//
// The auth migration set in migrations/ runs as supatype_auth_admin in the auth namespace. A feature
// that keeps tables in a schema of its own cannot use it, and the server never creates the schema:
// the Postgres image or the provisioner does, with the grants. Migrate checks the schema exists,
// fails with a clear message if it does not, and creates only tables inside it.
package serverdb

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrSchemaMissing is returned, wrapped, when the schema a set belongs to does not exist.
var ErrSchemaMissing = errors.New("serverdb: schema does not exist")

// MigrationSet is the migrations of one schema. Files holds NNNN_<name>.sql at its root, applied
// in number order. Forward only: there are no down files.
type MigrationSet struct {
	Schema string
	Files  fs.FS
}

// Migration is one parsed file of a set.
type Migration struct {
	Version int
	Name    string
	SQL     string
}

var filePattern = regexp.MustCompile(`^(\d{4})_([A-Za-z0-9_]+)\.sql$`)

// Load reads and orders the set's files. Anything that is not NNNN_name.sql is ignored, so a
// placeholder file can keep an otherwise empty directory in an embed. Two files with the same
// number are an error.
func (set MigrationSet) Load() ([]Migration, error) {
	entries, err := fs.ReadDir(set.Files, ".")
	if err != nil {
		return nil, fmt.Errorf("serverdb: read migrations for %s: %w", set.Schema, err)
	}
	var out []Migration
	seen := map[int]string{}
	for _, e := range entries {
		m := filePattern.FindStringSubmatch(e.Name())
		if m == nil || e.IsDir() {
			continue
		}
		version, _ := strconv.Atoi(m[1])
		if prev, dup := seen[version]; dup {
			return nil, fmt.Errorf("serverdb: %s and %s share version %d", prev, e.Name(), version)
		}
		seen[version] = e.Name()
		body, err := fs.ReadFile(set.Files, e.Name())
		if err != nil {
			return nil, fmt.Errorf("serverdb: read %s: %w", e.Name(), err)
		}
		out = append(out, Migration{Version: version, Name: m[2], SQL: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// MissingSchemaMessage is what an operator reads when the schema was never created.
func MissingSchemaMessage(schema string) string {
	return fmt.Sprintf("schema %q does not exist: the Postgres image or the provisioner must create it (work item F3)", schema)
}

// Migrate applies the set's pending files to pool, each once, in order. It never runs CREATE SCHEMA.
// The whole run is one transaction under a per-schema advisory lock, so replicas starting together
// take turns and a failed file leaves nothing half applied.
func Migrate(ctx context.Context, pool *pgxpool.Pool, set MigrationSet) error {
	migrations, err := set.Load()
	if err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("serverdb: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext('supatype.serverdb.' || $1::text))`, set.Schema); err != nil {
		return fmt.Errorf("serverdb: lock %s: %w", set.Schema, err)
	}
	if err := requireSchema(ctx, tx, set.Schema); err != nil {
		return err
	}
	if err := applyPending(ctx, tx, set.Schema, migrations); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("serverdb: commit %s: %w", set.Schema, err)
	}
	return nil
}

func requireSchema(ctx context.Context, tx pgx.Tx, schema string) error {
	var exists bool
	err := tx.QueryRow(ctx, `select exists (select 1 from pg_namespace where nspname = $1)`, schema).Scan(&exists)
	if err != nil {
		return fmt.Errorf("serverdb: look up schema %s: %w", schema, err)
	}
	if !exists {
		return fmt.Errorf("%w: %s", ErrSchemaMissing, MissingSchemaMessage(schema))
	}
	return nil
}

func applyPending(ctx context.Context, tx pgx.Tx, schema string, migrations []Migration) error {
	ledger := pgx.Identifier{schema, "schema_migrations"}.Sanitize()
	create := `create table if not exists ` + ledger + ` (
		version    int primary key,
		name       text not null,
		applied_at timestamptz not null default now()
	)`
	if _, err := tx.Exec(ctx, create); err != nil {
		return fmt.Errorf("serverdb: create ledger in %s: %w", schema, err)
	}
	applied, err := appliedVersions(ctx, tx, ledger)
	if err != nil {
		return err
	}
	for _, m := range migrations {
		if applied[m.Version] {
			continue
		}
		if _, err := tx.Exec(ctx, m.SQL); err != nil {
			return fmt.Errorf("serverdb: %s migration %04d_%s: %w", schema, m.Version, m.Name, err)
		}
		if _, err := tx.Exec(ctx, `insert into `+ledger+` (version, name) values ($1, $2)`, m.Version, m.Name); err != nil {
			return fmt.Errorf("serverdb: record %s migration %04d: %w", schema, m.Version, err)
		}
	}
	return nil
}

func appliedVersions(ctx context.Context, tx pgx.Tx, ledger string) (map[int]bool, error) {
	rows, err := tx.Query(ctx, `select version from `+ledger)
	if err != nil {
		return nil, fmt.Errorf("serverdb: read ledger: %w", err)
	}
	defer rows.Close()
	out := map[int]bool{}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("serverdb: read ledger: %w", err)
		}
		out[v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("serverdb: read ledger: %w", err)
	}
	return out, nil
}

// IsSchemaMissing reports whether err is the missing-schema failure.
func IsSchemaMissing(err error) bool {
	return errors.Is(err, ErrSchemaMissing)
}
