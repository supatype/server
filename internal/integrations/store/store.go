// Package store is the integrations schema's database access: one pool on the server's SQL login,
// and the migrations that create the tables inside the schema. The schema itself comes from the
// Postgres image or the provisioner (see serverdb).
package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/supatype/server/internal/pgdial"
)

// Schema is the Postgres schema every table of this package lives in.
const Schema = "integrations"

// Store holds the pool the integration tables are read and written on.
type Store struct {
	pool *pgxpool.Pool
}

// Open connects to dsn. It does not touch the schema: call Migrate for that.
func Open(ctx context.Context, dsn string) (*Store, error) {
	if dsn == "" {
		return nil, errors.New("integrations store: no database DSN")
	}
	pool, err := pgdial.NewPool(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("integrations store: open: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("integrations store: ping: %w", err)
	}
	return &Store{pool: pool}, nil
}

// Pool is the underlying pool, for the packages that run their own statements in a transaction.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// Close releases the pool.
func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}
