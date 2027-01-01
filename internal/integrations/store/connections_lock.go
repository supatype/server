package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrConnectionLocked is returned by LockConnection without wait when another transaction, usually
// another replica renewing the same key, holds the row.
var ErrConnectionLocked = errors.New("integrations store: connection is locked by another transaction")

// ConnectionRef names one connection row.
type ConnectionRef struct {
	Integration string
	Tenant      string
}

// DueQuery picks the connections of one integration that need a new key.
type DueQuery struct {
	Integration string
	// ExpiresBefore selects keys that expire at or before this time.
	ExpiresBefore time.Time
	// KeptBefore, when set, also selects keys last renewed at or before this time (a renewal secret
	// that only stays valid while it is used).
	KeptBefore *time.Time
	// SwapStaleBefore: a swap marked attempted since before this time is treated as abandoned. A
	// fresher one is in flight and its connection is left alone.
	SwapStaleBefore time.Time
	// Swap also selects the connections due for a one-off key swap: a key that never expires whose swap
	// is not done, and a swap recorded as attempted that has gone stale. A fresh attempt is never selected.
	Swap  bool
	Limit int
}

// ConnectionUpdate is a new key for a locked row. Renewal and RenewalExpiresAt are written only when
// Renewal is set, so an answer that issues no new renewal secret leaves the old one in place.
type ConnectionUpdate struct {
	Sealed           Sealed
	KeyExpiresAt     *time.Time
	RenewalExpiresAt *time.Time
	Scopes           []string
	KeySwap          *KeySwap
}

// ConnectionLock is one connection row held for update inside a transaction. Every method works on
// that transaction; nothing is visible to others until Commit.
type ConnectionLock interface {
	// Row is the row as it was when the lock was taken.
	Row() *Connection
	// Update stores a new key and marks the row freshly renewed.
	Update(ctx context.Context, u ConnectionUpdate) error
	// SetState moves the row to a state: needs_reauth.
	SetState(ctx context.Context, state string) error
	// SetKeySwap writes the key swap bookkeeping alone.
	SetKeySwap(ctx context.Context, swap KeySwap) error
	// Remove marks the row removed and clears every sealed column and what was kept beside a pasted key.
	Remove(ctx context.Context) error
	Commit(ctx context.Context) error
	// Rollback is safe to call after Commit and is meant for defer.
	Rollback(ctx context.Context)
}

// DueConnections lists the connections of one integration whose key needs renewing, oldest first.
// Static connections are never listed.
func (s *Store) DueConnections(ctx context.Context, q DueQuery) ([]ConnectionRef, error) {
	rows, err := s.pool.Query(ctx,
		`select integration, tenant from integrations.connections
		  where integration = $1 and state = $2 and key_kind <> 'static'
		    and (key_swap is null or key_swap->>'state' <> $3 or (key_swap->>'attempted_at')::timestamptz < $4)
		    and (key_expires_at <= $5 or ($6::timestamptz is not null and last_renewed_at <= $6::timestamptz)
		         or ($8::boolean and (key_swap->>'state' = $3
		              or (key_expires_at is null and (key_swap is null or key_swap->>'state' <> $9)))))
		  order by coalesce(key_expires_at, last_renewed_at) limit $7`,
		q.Integration, ConnectionActive, KeySwapAttempted, q.SwapStaleBefore, q.ExpiresBefore, q.KeptBefore, q.Limit, q.Swap, KeySwapDone)
	if err != nil {
		return nil, fmt.Errorf("integrations store: list due connections: %w", err)
	}
	defer rows.Close()
	var out []ConnectionRef
	for rows.Next() {
		var ref ConnectionRef
		if err := rows.Scan(&ref.Integration, &ref.Tenant); err != nil {
			return nil, fmt.Errorf("integrations store: read due connection: %w", err)
		}
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("integrations store: list due connections: %w", err)
	}
	return out, nil
}

// LockConnection opens a transaction and locks the row. With wait false a row held by someone else is
// skipped and ErrConnectionLocked is returned, so two replicas never work the same row; with wait
// true it queues behind the holder. A missing row is ErrNoConnection either way.
func (s *Store) LockConnection(ctx context.Context, integration, tenant string, wait bool) (ConnectionLock, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("integrations store: begin: %w", err)
	}
	query := `select ` + connectionColumns + ` from integrations.connections where integration = $1 and tenant = $2 for update`
	if !wait {
		query += ` skip locked`
	}
	row, err := scanConnection(tx.QueryRow(ctx, query, integration, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.missingOrLocked(ctx, tx, integration, tenant)
		_ = tx.Rollback(ctx)
		return nil, err
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, fmt.Errorf("integrations store: lock connection: %w", err)
	}
	return &pgLock{tx: tx, row: row}, nil
}

// missingOrLocked tells the two reasons a skip-locked read found nothing apart.
func (s *Store) missingOrLocked(ctx context.Context, tx pgx.Tx, integration, tenant string) error {
	var exists bool
	if err := tx.QueryRow(ctx,
		`select exists (select 1 from integrations.connections where integration = $1 and tenant = $2)`,
		integration, tenant).Scan(&exists); err != nil {
		return fmt.Errorf("integrations store: look up connection: %w", err)
	}
	if exists {
		return ErrConnectionLocked
	}
	return ErrNoConnection
}

type pgLock struct {
	tx  pgx.Tx
	row *Connection
}

func (l *pgLock) Row() *Connection { return l.row }

func (l *pgLock) Update(ctx context.Context, u ConnectionUpdate) error {
	scopes := u.Scopes
	if scopes == nil {
		scopes = l.row.Scopes
	}
	if scopes == nil {
		scopes = []string{}
	}
	_, err := l.tx.Exec(ctx,
		`update integrations.connections set
			key_sealed = $2, key_expires_at = $3, key_id = $4, scopes = $5,
			renewal_sealed = coalesce($6::text, renewal_sealed),
			renewal_expires_at = case when $6::text is not null then $7::timestamptz else renewal_expires_at end,
			key_swap = coalesce($8::jsonb, key_swap),
			last_renewed_at = now(), updated_at = now()
		 where id = $1::uuid`,
		l.row.ID, u.Sealed.Key, u.KeyExpiresAt, u.Sealed.KeyID, scopes, u.Sealed.Renewal, u.RenewalExpiresAt, u.KeySwap)
	if err != nil {
		return fmt.Errorf("integrations store: update connection: %w", err)
	}
	return nil
}

func (l *pgLock) SetState(ctx context.Context, state string) error {
	if _, err := l.tx.Exec(ctx,
		`update integrations.connections set state = $2, updated_at = now() where id = $1::uuid`,
		l.row.ID, state); err != nil {
		return fmt.Errorf("integrations store: set connection state: %w", err)
	}
	return nil
}

func (l *pgLock) SetKeySwap(ctx context.Context, swap KeySwap) error {
	if _, err := l.tx.Exec(ctx,
		`update integrations.connections set key_swap = $2::jsonb, updated_at = now() where id = $1::uuid`,
		l.row.ID, swap); err != nil {
		return fmt.Errorf("integrations store: set key swap: %w", err)
	}
	return nil
}

func (l *pgLock) Remove(ctx context.Context) error {
	if _, err := l.tx.Exec(ctx,
		`update integrations.connections set state = $2, key_sealed = null, key_expires_at = null,
			renewal_sealed = null, renewal_expires_at = null, key_id = null, `+clearPasted+`, updated_at = now()
		 where id = $1::uuid`,
		l.row.ID, ConnectionRemoved); err != nil {
		return fmt.Errorf("integrations store: remove connection: %w", err)
	}
	return nil
}

func (l *pgLock) Commit(ctx context.Context) error {
	if err := l.tx.Commit(ctx); err != nil {
		return fmt.Errorf("integrations store: commit connection: %w", err)
	}
	return nil
}

func (l *pgLock) Rollback(ctx context.Context) { _ = l.tx.Rollback(ctx) }
