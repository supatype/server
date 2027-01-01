package emaildesigns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// SaveDraft saves a new version. base is the newest version the editor started from, 0 for none; a
// newer one answers *ConflictError. by is the user who saved it, or empty.
func (s *Store) SaveDraft(ctx context.Context, name string, base int, design json.RawMessage, by string) (Version, error) {
	if err := s.admit(name, design); err != nil {
		return Version{}, err
	}
	return s.addVersion(ctx, name, func(_ pgx.Tx, latest int) (newVersion, error) {
		if latest != base {
			return newVersion{}, &ConflictError{Latest: latest}
		}
		return newVersion{design: design, by: by}, nil
	})
}

// Restore copies an old version to a new draft. It publishes nothing.
func (s *Store) Restore(ctx context.Context, name string, n int, by string) (Version, error) {
	if !s.rules.Declared(name) {
		return Version{}, ErrNotDeclared
	}
	return s.addVersion(ctx, name, func(tx pgx.Tx, _ int) (newVersion, error) {
		old, err := versionOf(ctx, tx, name, n)
		return newVersion{design: old.Design, by: by, restoredFrom: &n}, err
	})
}

// admit is every check a saved design passes.
func (s *Store) admit(name string, design json.RawMessage) error {
	if !s.rules.Declared(name) {
		return ErrNotDeclared
	}
	return checkShape(design)
}

// admitLive is every check a design passes before it can be sent.
func (s *Store) admitLive(name string, design json.RawMessage) error {
	if err := s.admit(name, design); err != nil {
		return err
	}
	if s.rules.Check == nil {
		return nil
	}
	if err := s.rules.Check(name, design); err != nil {
		return invalid("%v", err)
	}
	return nil
}

type newVersion struct {
	design       json.RawMessage
	by           string
	restoredFrom *int
}

// locked runs fn in a transaction that holds the email's row, so that changes to one email take
// turns. latest is its newest version.
func (s *Store) locked(ctx context.Context, name string, fn func(tx pgx.Tx, latest int) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("emaildesigns: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The update of a row that is already there is what locks it.
	if _, err := tx.Exec(ctx, `insert into email.designs (name) values ($1)
		on conflict (name) do update set name = excluded.name`, name); err != nil {
		return fmt.Errorf("emaildesigns: lock: %w", err)
	}
	var latest int
	if err := tx.QueryRow(ctx, `select coalesce(max(version), 0) from email.design_versions
		where name = $1`, name).Scan(&latest); err != nil {
		return fmt.Errorf("emaildesigns: read the newest version: %w", err)
	}
	if err := fn(tx, latest); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) addVersion(ctx context.Context, name string, next func(pgx.Tx, int) (newVersion, error)) (Version, error) {
	var out Version
	err := s.locked(ctx, name, func(tx pgx.Tx, latest int) error {
		v, err := next(tx, latest)
		if err != nil {
			return err
		}
		if err := insertVersion(ctx, tx, name, latest+1, v); err != nil {
			return err
		}
		out, err = versionOf(ctx, tx, name, latest+1)
		return err
	})
	return out, err
}

func insertVersion(ctx context.Context, tx pgx.Tx, name string, n int, v newVersion) error {
	_, err := tx.Exec(ctx, `insert into email.design_versions (name, version, design, created_by, restored_from)
		values ($1, $2, $3, nullif($4, ''), $5)`, name, n, v.design, v.by, v.restoredFrom)
	if err != nil {
		return storeError(err)
	}
	if _, err := tx.Exec(ctx, `update email.designs set updated_at = now() where name = $1`, name); err != nil {
		return fmt.Errorf("emaildesigns: save: %w", err)
	}
	return prune(ctx, tx, name, n)
}

// storeError names the design when Postgres refuses its content (SQLSTATE class 22, data
// exception), such as a NUL character, which jsonb cannot hold.
func storeError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && strings.HasPrefix(pg.Code, "22") {
		return invalid("it holds text or a number the database cannot store")
	}
	return fmt.Errorf("emaildesigns: save: %w", err)
}

// prune keeps the newest KeptVersions versions, and the published one however old it is.
func prune(ctx context.Context, tx pgx.Tx, name string, newest int) error {
	_, err := tx.Exec(ctx, `delete from email.design_versions v using email.designs d
		where d.name = v.name and v.name = $1 and v.version <= $2
			and v.version is distinct from d.live_version`, name, newest-KeptVersions)
	if err != nil {
		return fmt.Errorf("emaildesigns: prune: %w", err)
	}
	return nil
}

// Publish makes a saved version the one that is sent: version n, or the newest when n is 0.
func (s *Store) Publish(ctx context.Context, name string, n int, by string) (Published, error) {
	if !s.rules.Declared(name) {
		return Published{}, ErrNotDeclared
	}
	var out Published
	err := s.locked(ctx, name, func(tx pgx.Tx, latest int) error {
		if n == 0 {
			n = latest
		}
		v, err := versionOf(ctx, tx, name, n)
		if err != nil {
			return err
		}
		if err := s.admitLive(name, v.Design); err != nil {
			return err
		}
		out, err = setLive(ctx, tx, name, v, by)
		return err
	})
	if err != nil {
		return Published{}, err
	}
	return out, nil
}

// setLive makes v the published design.
func setLive(ctx context.Context, tx pgx.Tx, name string, v Version, by string) (Published, error) {
	out := Published{Version: v.Version, Design: v.Design}
	err := tx.QueryRow(ctx, `update email.designs set live = $2, live_version = $3,
			published_at = now(), published_by = nullif($4, ''), updated_at = now()
		where name = $1 returning published_at, published_by`, name, v.Design, v.Version, by).
		Scan(&out.PublishedAt, &out.PublishedBy)
	if err != nil {
		return Published{}, fmt.Errorf("emaildesigns: publish: %w", err)
	}
	out.PublishedAt = out.PublishedAt.UTC()
	return out, nil
}
