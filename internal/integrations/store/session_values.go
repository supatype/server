package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// holderLimit is how many holders a lookup by value reads: two are enough to tell none, one and
// more than one apart.
const holderLimit = 2

// decodeSessionValues reads the jsonb of session_values. A number stays a json.Number, so a large
// id keeps every digit. An empty column is an empty map, never nil.
func decodeSessionValues(raw []byte) (map[string]any, error) {
	out := map[string]any{}
	if len(raw) == 0 {
		return out, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("integrations store: read session values: %w", err)
	}
	return out, nil
}

// SessionValues returns the values stored on a connection. A tenant with no connection has none, so
// it is an empty map and not an error: a row written for it is simply written without them.
func (s *Store) SessionValues(ctx context.Context, integration, tenant string) (map[string]any, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx,
		`select session_values from integrations.connections where integration = $1 and tenant = $2`,
		integration, tenant).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("integrations store: read session values: %w", err)
	}
	return decodeSessionValues(raw)
}

// MergeSessionValues adds values to the connection's stored ones. A name already held is replaced and
// the others are kept. It returns ErrNoConnection when the pair has no row. An empty set changes
// nothing.
func (s *Store) MergeSessionValues(ctx context.Context, integration, tenant string, values map[string]any) error {
	if len(values) == 0 {
		return nil
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return fmt.Errorf("integrations store: write session values: %w", err)
	}
	tag, err := s.pool.Exec(ctx,
		`update integrations.connections set session_values = session_values || $3::jsonb, updated_at = now()
		 where integration = $1 and tenant = $2`,
		integration, tenant, string(raw))
	if err != nil {
		return fmt.Errorf("integrations store: write session values: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNoConnection
	}
	return nil
}

// ActiveTenantsHolding returns the tenants of the integration's active connections whose stored
// value for name is value, at most two. The value is compared as text, so the number 42 and the
// string "42" both match. An error is never "none found": that is an empty list.
func (s *Store) ActiveTenantsHolding(ctx context.Context, integration, name, value string) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`select tenant from integrations.connections
		 where integration = $1 and state = $2 and session_values ? $3 and session_values ->> $3 = $4
		 order by tenant limit $5`,
		integration, ConnectionActive, name, value, holderLimit)
	if err != nil {
		return nil, fmt.Errorf("integrations store: find by session value: %w", err)
	}
	defer rows.Close()
	var tenants []string
	for rows.Next() {
		var tenant string
		if err := rows.Scan(&tenant); err != nil {
			return nil, fmt.Errorf("integrations store: read tenant: %w", err)
		}
		tenants = append(tenants, tenant)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("integrations store: find by session value: %w", err)
	}
	return tenants, nil
}
