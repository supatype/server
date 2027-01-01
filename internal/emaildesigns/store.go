package emaildesigns

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/supatype/server/internal/pgdial"
	"github.com/supatype/server/internal/serverdb"
)

// Schema is the Postgres schema the designs live in. The engine makes it.
const Schema = "email"

//go:embed migrations
var migrationFiles embed.FS

// Migrations is the schema's migration set.
func Migrations() (serverdb.MigrationSet, error) {
	files, err := fs.Sub(migrationFiles, "migrations")
	return serverdb.MigrationSet{Schema: Schema, Files: files}, err
}

// Rules is what the store asks before it takes a change.
type Rules struct {
	// Declared says whether the project declares an email of this name right now.
	Declared func(name string) bool
	// Check is the renderer's own check of a design, made when it is published. A draft needs only the
	// right shape, so that half finished work can be saved. Nil means the shape check alone.
	Check func(name string, design json.RawMessage) error
}

// Store reads and writes the designs.
type Store struct {
	pool  *pgxpool.Pool
	rules Rules
}

// OpenStore opens the project database and applies the email migrations. It fails with
// serverdb.ErrSchemaMissing while the schema is not there.
func OpenStore(ctx context.Context, dsn string, rules Rules) (*Store, error) {
	pool, err := pgdial.NewPool(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("emaildesigns: open: %w", err)
	}
	set, err := Migrations()
	if err == nil {
		err = serverdb.Migrate(ctx, pool, set)
	}
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("emaildesigns: %w", err)
	}
	return &Store{pool: pool, rules: rules}, nil
}

// Close releases the pool.
func (s *Store) Close() { s.pool.Close() }

// Live returns the published design, which is the only one that may be sent.
func (s *Store) Live(ctx context.Context, name string) (Published, error) {
	var p Published
	err := s.pool.QueryRow(ctx, `select live_version, live, published_at, published_by
		from email.designs where name = $1 and live is not null`, name).
		Scan(&p.Version, &p.Design, &p.PublishedAt, &p.PublishedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return Published{}, ErrNotPublished
	}
	if err != nil {
		return Published{}, fmt.Errorf("emaildesigns: read the published design: %w", err)
	}
	p.PublishedAt = p.PublishedAt.UTC()
	return p, nil
}

// States is where the stored email called only stands, by name, or every one when only is empty.
func (s *Store) States(ctx context.Context, only string) (map[string]State, error) {
	rows, err := s.pool.Query(ctx, `select d.name, coalesce(max(v.version), 0), d.live_version,
			d.published_at, d.published_by, d.updated_at
		from email.designs d left join email.design_versions v on v.name = d.name
		where $1 = '' or d.name = $1 group by d.name`, only)
	if err != nil {
		return nil, fmt.Errorf("emaildesigns: list: %w", err)
	}
	defer rows.Close()
	out := map[string]State{}
	for rows.Next() {
		var name string
		var st State
		if err := rows.Scan(&name, &st.DraftVersion, &st.LiveVersion, &st.PublishedAt, &st.PublishedBy, &st.UpdatedAt); err != nil {
			return nil, fmt.Errorf("emaildesigns: list: %w", err)
		}
		st.PublishedAt, st.UpdatedAt = utc(st.PublishedAt), utc(st.UpdatedAt)
		st.Unpublished = st.LiveVersion == nil || *st.LiveVersion != st.DraftVersion
		out[name] = st
	}
	return out, rows.Err()
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

const versionColumns = `v.version, v.design, v.created_at, v.created_by, v.restored_from,
	v.version is not distinct from d.live_version`

const versionFrom = ` from email.design_versions v join email.designs d on d.name = v.name`

func scanVersion(r pgx.Row) (Version, error) {
	var v Version
	err := r.Scan(&v.Version, &v.Design, &v.CreatedAt, &v.CreatedBy, &v.RestoredFrom, &v.Live)
	if errors.Is(err, pgx.ErrNoRows) {
		return Version{}, ErrNotFound
	}
	if err != nil {
		return Version{}, fmt.Errorf("emaildesigns: read a version: %w", err)
	}
	v.CreatedAt = v.CreatedAt.UTC()
	return v, nil
}

// querier is a pool or a transaction.
type querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func versionOf(ctx context.Context, q querier, name string, n int) (Version, error) {
	return scanVersion(q.QueryRow(ctx, `select `+versionColumns+versionFrom+`
		where v.name = $1 and v.version = $2`, name, n))
}

// Version returns one saved version with its design.
func (s *Store) Version(ctx context.Context, name string, n int) (Version, error) {
	return versionOf(ctx, s.pool, name, n)
}

// History returns saved versions newest first, without their designs. before is the last version of
// the previous page, or 0.
func (s *Store) History(ctx context.Context, name string, limit, before int) ([]Version, error) {
	rows, err := s.pool.Query(ctx, `select v.version, null::jsonb, v.created_at, v.created_by,
			v.restored_from, v.version is not distinct from d.live_version`+versionFrom+`
		where v.name = $1 and ($2::bigint = 0 or v.version < $2::bigint)
		order by v.version desc limit $3`, name, before, limit)
	if err != nil {
		return nil, fmt.Errorf("emaildesigns: history: %w", err)
	}
	defer rows.Close()
	out := []Version{}
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
