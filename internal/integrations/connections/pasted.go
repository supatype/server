package connections

import (
	"context"
	"errors"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// noTenant is the tenant of a pasted connection: the project holds one key for itself.
const noTenant = ""

// ErrNotPasted is returned for an integration whose key does not come from a person.
var ErrNotPasted = errors.New("connections: this integration does not take a pasted key")

// EncryptionOn reports whether a key could be stored now.
func (m *Manager) EncryptionOn() bool { return m.cipher.Enabled() }

// pastedSpec is the connection settings of an integration that takes a pasted key.
func (m *Manager) pastedSpec(integration string) (spec.Connection, error) {
	conn, err := m.connectionSpec(integration)
	if err != nil {
		return spec.Connection{}, err
	}
	if conn.Obtain != spec.ObtainPasted {
		return spec.Connection{}, ErrNotPasted
	}
	return conn, nil
}

// pastedRow is the stored connection of an integration, nil when no key is connected.
func (m *Manager) pastedRow(ctx context.Context, integration string) (*store.Connection, error) {
	row, err := m.store.GetConnection(ctx, integration, noTenant)
	if errors.Is(err, ErrNoConnection) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row.State != store.ConnectionActive || row.KeySealed == nil {
		return nil, nil
	}
	return row, nil
}

// EventSecret is the secret kept with an integration's pasted connection that signs its events. It
// reports false when the integration takes no pasted key, or none is connected, or no secret came
// with it. A secret that is kept but cannot be opened is an error, never a false.
func (m *Manager) EventSecret(ctx context.Context, integration string) (string, bool, error) {
	if _, err := m.pastedSpec(integration); err != nil {
		return "", false, nil
	}
	row, err := m.pastedRow(ctx, integration)
	if err != nil || row == nil || row.EventSecretSealed == nil {
		return "", false, err
	}
	plain, err := m.cipher.Open(row.ID, PurposeEventSecret, *row.EventSecretSealed)
	if err != nil {
		return "", false, err
	}
	return string(plain), true, nil
}
