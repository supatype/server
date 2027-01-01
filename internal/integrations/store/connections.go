package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gofrs/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrNoConnection is returned when no connection row exists for an integration and tenant.
var ErrNoConnection = errors.New("integrations store: no connection")

// Connection states, as the state column holds them.
const (
	ConnectionActive      = "active"
	ConnectionNeedsReauth = "needs_reauth"
	ConnectionRemoved     = "removed"
)

// Connection is one row of integrations.connections. The sealed columns are exactly what is stored:
// the connections package decides whether they are wrapped, and this package never reads inside them.
type Connection struct {
	ID               string
	Integration      string
	Tenant           string
	State            string
	KeyKind          string
	Scopes           []string
	KeySealed        *string
	KeyExpiresAt     *time.Time
	RenewalSealed    *string
	RenewalExpiresAt *time.Time
	KeyID            *string
	LastRenewedAt    *time.Time
	KeySwap          *KeySwap
	// SessionValues are the values the connection's session lookup found, keyed by the app_metadata
	// name without its prefix. A number is a json.Number, so no precision is lost. Never nil.
	SessionValues map[string]any
	// EventSecretSealed is the sealed secret that signs the service's events, nil when none is held.
	EventSecretSealed *string
	// Details is what may be shown about a pasted connection, and SetupState what its setup hook needs
	// to undo its work. Both are JSON objects and neither holds a secret.
	Details    json.RawMessage
	SetupState json.RawMessage
	// ConnectedBy is the Studio user who pasted the key, and ConnectedAt when.
	ConnectedBy *string
	ConnectedAt *time.Time
	// SiteAddress is the project's own site, given beside a pasted key. Nil when none was.
	SiteAddress *string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// Replaced is the row a PutConnection wrote over, when that row held a key. It is read under the
	// same lock as the write, so of two people replacing a key at once each sees what they displaced.
	Replaced *Connection
}

// Key swap states, as the key_swap column holds them.
const (
	// KeySwapAttempted is written and committed before the swap request is sent, so a crash between
	// the request and the answer is visible afterwards.
	KeySwapAttempted = "attempted"
	// KeySwapDone is written with the new key. A swap is one-off: it is not repeated once done.
	KeySwapDone = "done"
	// KeySwapFailed is written when the outside service refused the swap, so it may be tried again.
	KeySwapFailed = "failed"
)

// KeySwap is the one-off key swap bookkeeping of a connection.
type KeySwap struct {
	State       string    `json:"state"`
	AttemptedAt time.Time `json:"attempted_at"`
}

// Sealed is what a SealFunc hands back for one row: the values for the sealed columns and the id of
// the encryption key used, nil when the values are stored plain.
type Sealed struct {
	Key         *string
	Renewal     *string
	EventSecret *string
	KeyID       *string
}

// SealFunc wraps a row's secrets. It is called with the row's id, which is part of how each value is
// bound to its row, so it can only run once the row's id is known.
type SealFunc func(rowID string) (Sealed, error)

// PutConnection is the request to store or replace the key of one (integration, tenant) pair.
type PutConnection struct {
	Integration      string
	Tenant           string
	KeyKind          string
	Scopes           []string
	KeyExpiresAt     *time.Time
	RenewalExpiresAt *time.Time
	Seal             SealFunc
	// Pasted is set for a key a person pasted.
	Pasted *PastedDetails
}

// PastedDetails is what is kept beside a pasted key. See Connection for the two JSON objects.
type PastedDetails struct {
	Details     json.RawMessage
	SetupState  json.RawMessage
	ConnectedBy string
	// SiteAddress is the project's own site. Empty keeps the one the connection already has.
	SiteAddress string
}

const connectionColumns = `id::text, integration, tenant, state, key_kind, scopes, key_sealed, key_expires_at,
	renewal_sealed, renewal_expires_at, key_id, last_renewed_at, key_swap, session_values,
	event_secret_sealed, details, setup_state, connected_by, connected_at, site_address, created_at, updated_at`

func scanConnection(row pgx.Row) (*Connection, error) {
	var (
		c      Connection
		values []byte
	)
	err := row.Scan(&c.ID, &c.Integration, &c.Tenant, &c.State, &c.KeyKind, &c.Scopes, &c.KeySealed,
		&c.KeyExpiresAt, &c.RenewalSealed, &c.RenewalExpiresAt, &c.KeyID, &c.LastRenewedAt, &c.KeySwap,
		&values, &c.EventSecretSealed, &c.Details, &c.SetupState, &c.ConnectedBy, &c.ConnectedAt, &c.SiteAddress, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if c.SessionValues, err = decodeSessionValues(values); err != nil {
		return nil, err
	}
	return &c, nil
}

// GetConnection reads the row for an integration and tenant, or ErrNoConnection.
func (s *Store) GetConnection(ctx context.Context, integration, tenant string) (*Connection, error) {
	row := s.pool.QueryRow(ctx,
		`select `+connectionColumns+` from integrations.connections where integration = $1 and tenant = $2`,
		integration, tenant)
	c, err := scanConnection(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoConnection
	}
	if err != nil {
		return nil, fmt.Errorf("integrations store: read connection: %w", err)
	}
	return c, nil
}

// HasConnection reports whether the tenant has a stored connection that has not been removed. A
// connection that needs the owner to sign in again still counts: the tenant is known.
func (s *Store) HasConnection(ctx context.Context, integration, tenant string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx,
		`select exists (select 1 from integrations.connections where integration = $1 and tenant = $2 and state <> $3)`,
		integration, tenant, ConnectionRemoved).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("integrations store: look up connection: %w", err)
	}
	return exists, nil
}

// clearPasted empties the columns only a pasted connection fills.
const clearPasted = `event_secret_sealed = null, details = '{}', setup_state = '{}', connected_by = null, connected_at = null, site_address = null`

// ResetConnection marks an integration tenant's connection removed and clears its sealed secrets,
// so the next token-exchange sign-in obtains and stores a fresh key. It reports whether a connection
// existed and was not already removed.
func (s *Store) ResetConnection(ctx context.Context, integration, tenant string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`update integrations.connections set
			state = $1, key_sealed = null, key_expires_at = null, renewal_sealed = null,
			renewal_expires_at = null, key_id = null, key_swap = null, `+clearPasted+`, updated_at = now()
		 where integration = $2 and tenant = $3 and state <> $1`,
		ConnectionRemoved, integration, tenant)
	if err != nil {
		return false, fmt.Errorf("integrations store: reset connection: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// PutConnection stores or replaces the key for an integration and tenant and returns the row. The row
// is claimed first, so its id is settled before anything is sealed with it, and two callers racing on
// a new pair end up sealing against the same row. A replaced row becomes active again.
func (s *Store) PutConnection(ctx context.Context, in PutConnection) (*Connection, error) {
	if in.Seal == nil {
		return nil, errors.New("integrations store: put connection: no seal function")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("integrations store: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	newID, err := uuid.NewV4()
	if err != nil {
		return nil, fmt.Errorf("integrations store: new id: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`insert into integrations.connections (id, integration, tenant, key_kind) values ($1::uuid, $2, $3, $4)
		 on conflict (integration, tenant) do nothing`,
		newID.String(), in.Integration, in.Tenant, in.KeyKind); err != nil {
		return nil, fmt.Errorf("integrations store: claim connection: %w", err)
	}
	was, err := scanConnection(tx.QueryRow(ctx,
		`select `+connectionColumns+` from integrations.connections where integration = $1 and tenant = $2 for update`,
		in.Integration, in.Tenant))
	if err != nil {
		return nil, fmt.Errorf("integrations store: lock connection: %w", err)
	}
	rowID := was.ID
	pasted := in.Pasted.columns()
	sealed, err := in.Seal(rowID)
	if err != nil {
		return nil, fmt.Errorf("integrations store: seal key: %w", err)
	}
	scopes := in.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	row := tx.QueryRow(ctx,
		`update integrations.connections set
			event_secret_sealed = $10, details = $11, setup_state = $12, connected_by = $13, connected_at = $14,
			site_address = case when $14::timestamptz is not null then coalesce($15, site_address) end,
			state = $2, key_kind = $3, scopes = $4, key_sealed = $5, key_expires_at = $6,
			renewal_sealed = $7, renewal_expires_at = $8, key_id = $9, last_renewed_at = now(), key_swap = null, updated_at = now()
		 where id = $1::uuid returning `+connectionColumns,
		rowID, ConnectionActive, in.KeyKind, scopes, sealed.Key, in.KeyExpiresAt,
		sealed.Renewal, in.RenewalExpiresAt, sealed.KeyID,
		sealed.EventSecret, pasted.details, pasted.state, pasted.by, pasted.at, pasted.site)
	c, err := scanConnection(row)
	if err != nil {
		return nil, fmt.Errorf("integrations store: write connection: %w", err)
	}
	if was.KeySealed != nil {
		c.Replaced = was
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("integrations store: commit connection: %w", err)
	}
	return c, nil
}
