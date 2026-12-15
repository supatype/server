package connections

import (
	"context"
	"errors"

	"github.com/supatype/server/internal/integrations/store"
)

// ErrAmbiguousMatch: more than one active connection of the integration holds the value asked for
// (409 ambiguous_match).
var ErrAmbiguousMatch = errors.New("connections: more than one connection holds the value")

// SessionValues returns the values saved on the tenant's connection, or ErrNoConnection when it has
// none. A removed connection still answers, since its values are not secret keys.
func (m *Manager) SessionValues(ctx context.Context, integration, tenant string) (map[string]any, error) {
	row, err := m.store.GetConnection(ctx, integration, tenant)
	if err != nil {
		return nil, err
	}
	return row.SessionValues, nil
}

// SaveSessionValues merges values into the tenant's connection.
func (m *Manager) SaveSessionValues(ctx context.Context, integration, tenant string, values map[string]any) error {
	return m.store.MergeSessionValues(ctx, integration, tenant, values)
}

// TenantHolding resolves a value to the one active connection of the integration that holds it. No
// holder is ErrNoConnection and more than one is ErrAmbiguousMatch. The value is compared as text.
func (m *Manager) TenantHolding(ctx context.Context, integration, name, value string) (string, error) {
	tenants, err := m.store.ActiveTenantsHolding(ctx, integration, name, value)
	switch {
	case err != nil:
		return "", err
	case len(tenants) == 0:
		return "", store.ErrNoConnection
	case len(tenants) > 1:
		return "", ErrAmbiguousMatch
	}
	return tenants[0], nil
}
