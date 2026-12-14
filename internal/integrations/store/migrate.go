package store

import (
	"context"
	"embed"
	"io/fs"

	"github.com/supatype/server/internal/serverdb"
)

// The files are 0002_events.sql and later, one per item that owns a table (0001 stays reserved for
// the image's own schema and grants). all: keeps the placeholder that holds the directory in git.
//
//go:embed all:migrations
var migrationFiles embed.FS

// Migrations is the schema's migration set.
func Migrations() (serverdb.MigrationSet, error) {
	files, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return serverdb.MigrationSet{}, err
	}
	return serverdb.MigrationSet{Schema: Schema, Files: files}, nil
}

// Migrate creates the tables inside the integrations schema, or fails with a message that says the
// schema is missing (serverdb.IsSchemaMissing) when the image or provisioner never created it.
func (s *Store) Migrate(ctx context.Context) error {
	set, err := Migrations()
	if err != nil {
		return err
	}
	return serverdb.Migrate(ctx, s.pool, set)
}
