package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

var emptyObject = json.RawMessage(`{}`)

// pastedColumns is what PutConnection writes to the columns of a pasted connection.
type pastedColumns struct {
	details, state json.RawMessage
	by             *string
	at             *time.Time
	site           *string
}

// columns are the values to write. A key that was not pasted clears every one of them.
func (p *PastedDetails) columns() pastedColumns {
	out := pastedColumns{details: emptyObject, state: emptyObject}
	if p == nil {
		return out
	}
	if len(p.Details) > 0 {
		out.details = p.Details
	}
	if len(p.SetupState) > 0 {
		out.state = p.SetupState
	}
	if p.ConnectedBy != "" {
		out.by = &p.ConnectedBy
	}
	if p.SiteAddress != "" {
		out.site = &p.SiteAddress
	}
	now := time.Now()
	out.at = &now
	return out
}

// RemovePasted clears a pasted connection that still holds the key it was read with, and stops its
// catch-up run. It reports false when the key was replaced or removed since, and then changes nothing.
func (s *Store) RemovePasted(ctx context.Context, was *Connection) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("integrations store: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx,
		`update integrations.connections set state = $1, key_sealed = null, key_id = null, `+clearPasted+`, updated_at = now()
		  where id = $2::uuid and key_sealed = $3`, ConnectionRemoved, was.ID, was.KeySealed)
	if err != nil {
		return false, fmt.Errorf("integrations store: remove pasted connection: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := tx.Exec(ctx,
		`delete from integrations.sync_state where integration = $1 and tenant = $2 and phase = $3`,
		was.Integration, was.Tenant, PhaseCatchUp); err != nil {
		return false, fmt.Errorf("integrations store: stop catch-up: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("integrations store: commit removal: %w", err)
	}
	return true, nil
}

// SetSiteAddress changes the site address of a pasted connection and nothing else. It reports false
// when no key is connected.
func (s *Store) SetSiteAddress(ctx context.Context, integration, tenant, address string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`update integrations.connections set site_address = $1, updated_at = now()
		  where integration = $2 and tenant = $3 and state = $4 and key_kind = 'pasted' and key_sealed is not null`,
		address, integration, tenant, ConnectionActive)
	if err != nil {
		return false, fmt.Errorf("integrations store: set site address: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

const (
	// restartCatchUpSQL makes a catch-up start from the beginning now, as a new key may belong to
	// another account. A run that is going is told to stop by losing its row's running state.
	restartCatchUpSQL = `insert into integrations.sync_state (integration, tenant, source_table, phase)
		values ($1, $2, '', 'catch_up')
		on conflict (integration, tenant, source_table, phase) do update
		   set status = 'due', cursor = null, due_at = now(), attempts = 0, last_error = null,
		       completed_at = null, updated_at = now()`

	// catchUpNowSQL brings the next run forward and keeps its place.
	catchUpNowSQL = `update integrations.sync_state set status = 'due', due_at = now(), attempts = 0, updated_at = now()
		where integration = $1 and tenant = $2 and phase = 'catch_up' and status <> 'running'`

	// missingCatchUpSQL gives a connection made before its integration had a catch-up its first run.
	missingCatchUpSQL = `insert into integrations.sync_state (integration, tenant, source_table, phase)
		select c.integration, c.tenant, '', 'catch_up' from integrations.connections c
		 where c.integration = $1 and c.state = 'active'
		on conflict (integration, tenant, source_table, phase) do nothing`
)

// CatchUpState is how an integration's catch-up run stands.
type CatchUpState struct {
	Status      string
	NextAt      time.Time
	CompletedAt *time.Time
	LastError   *string
}

// RestartCatchUp makes a connection's catch-up read everything again, starting now.
func (s *Store) RestartCatchUp(ctx context.Context, integration, tenant string) error {
	if _, err := s.pool.Exec(ctx, restartCatchUpSQL, integration, tenant); err != nil {
		return fmt.Errorf("integrations store: restart catch-up: %w", err)
	}
	return nil
}

// CatchUpNow brings the next catch-up forward. It changes nothing while one is running.
func (s *Store) CatchUpNow(ctx context.Context, integration, tenant string) error {
	if _, err := s.pool.Exec(ctx, catchUpNowSQL, integration, tenant); err != nil {
		return fmt.Errorf("integrations store: bring catch-up forward: %w", err)
	}
	return nil
}

// EnsureCatchUp gives every active connection of an integration a catch-up run if it has none.
func (s *Store) EnsureCatchUp(ctx context.Context, integration string) error {
	if _, err := s.pool.Exec(ctx, missingCatchUpSQL, integration); err != nil {
		return fmt.Errorf("integrations store: ensure catch-up: %w", err)
	}
	return nil
}

// SetupState reads what an integration's setup hook asked to have kept, nil when nothing is connected.
func (s *Store) SetupState(ctx context.Context, integration, tenant string) (json.RawMessage, error) {
	row, err := s.GetConnection(ctx, integration, tenant)
	if errors.Is(err, ErrNoConnection) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return row.SetupState, nil
}

// CatchUp reads how a connection's catch-up stands, nil when it has none.
func (s *Store) CatchUp(ctx context.Context, integration, tenant string) (*CatchUpState, error) {
	var c CatchUpState
	err := s.pool.QueryRow(ctx,
		`select status, due_at, completed_at, last_error from integrations.sync_state
		  where integration = $1 and tenant = $2 and phase = $3`,
		integration, tenant, PhaseCatchUp).Scan(&c.Status, &c.NextAt, &c.CompletedAt, &c.LastError)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("integrations store: read catch-up: %w", err)
	}
	return &c, nil
}
