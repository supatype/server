package connections

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// Errors a caller tells apart. Handlers map them to the codes of contract section 4.3.
var (
	// ErrNoConnection: the tenant has no stored key (404 no_connection).
	ErrNoConnection = store.ErrNoConnection
	// ErrNeedsReauth: the stored key can no longer be renewed and the owner must connect again (409).
	ErrNeedsReauth = errors.New("connections: connection needs the owner to connect again")
	// ErrRemoved: the connection was removed (410 removed).
	ErrRemoved = errors.New("connections: connection was removed")
	// ErrNotConfigured: the integration is not in the manifest or has no connection block.
	ErrNotConfigured = errors.New("connections: integration has no connection settings")
)

// Key is a usable key for one integration and tenant. Value is the secret: it must never be logged.
type Key struct {
	Value     string
	ExpiresAt *time.Time // nil when it does not expire or the expiry is unknown
	Scopes    []string
	Kind      string // the connection's obtain style
	// SiteAddress is the project's own site, given beside a pasted key. Empty when none was.
	SiteAddress string
}

// Store is what the manager needs from the connection table.
type Store interface {
	GetConnection(ctx context.Context, integration, tenant string) (*store.Connection, error)
	HasConnection(ctx context.Context, integration, tenant string) (bool, error)
	PutConnection(ctx context.Context, in store.PutConnection) (*store.Connection, error)
	DueConnections(ctx context.Context, q store.DueQuery) ([]store.ConnectionRef, error)
	LockConnection(ctx context.Context, integration, tenant string, wait bool) (store.ConnectionLock, error)
	MergeSessionValues(ctx context.Context, integration, tenant string, values map[string]any) error
	ActiveTenantsHolding(ctx context.Context, integration, name, value string) ([]string, error)
	RemovePasted(ctx context.Context, was *store.Connection) (bool, error)
	SetSiteAddress(ctx context.Context, integration, tenant, address string) (bool, error)
}

// Manager hands out keys: stored ones, opened from the connection table, and static ones, read from
// the integration's own secret setting. It also obtains, renews, swaps and removes stored ones.
type Manager struct {
	store   Store
	cipher  *Cipher
	set     func() *spec.Set
	secrets spec.Secrets

	client  *http.Client
	now     func() time.Time
	log     *logrus.Entry
	backoff backoffTable
	// connected, when set, is told after a connection was saved.
	connected func(ctx context.Context, integration, tenant string)
}

// NewManager wires a manager. set is read on every call, never held, so a reloaded manifest is seen.
func NewManager(st Store, cipher *Cipher, set func() *spec.Set, secrets spec.Secrets) *Manager {
	return &Manager{
		store: st, cipher: cipher, set: set, secrets: secrets,
		client:  newHTTPClient(),
		now:     time.Now,
		log:     logrus.WithField("component", "integrations"),
		backoff: backoffTable{next: map[string]retryState{}},
	}
}

// WithHTTPClient replaces the client used to call the outside service. Redirects are never followed
// by the default client, so a form carrying a secret cannot be forwarded; a replacement should keep
// that. Meant for tests and for a proxy-aware deployment.
func (m *Manager) WithHTTPClient(c *http.Client) *Manager {
	m.client = c
	return m
}

// WithOnConnected sets a function called after a connection was saved (a key obtained at sign-in, or
// stored by Save), so the first copy of the tenant's rows can be scheduled. It runs on the saving
// goroutine, must not fail the save, and should be quick. Set it before the manager serves.
func (m *Manager) WithOnConnected(fn func(ctx context.Context, integration, tenant string)) *Manager {
	m.connected = fn
	return m
}

// WithClock replaces the clock. Meant for tests.
func (m *Manager) WithClock(now func() time.Time) *Manager {
	m.now = now
	return m
}

// Current returns the key to use now for an integration and tenant.
//
// A static key is read from the definition's secret and never touches the store; the tenant is
// ignored, since one key serves every tenant. Any other kind is opened from the stored row. A row
// that needs the owner to connect again, or was removed, is an error and returns no key. Renewal is
// not done here: a key past its expiry is returned as stored, with ExpiresAt for the caller to judge.
func (m *Manager) Current(ctx context.Context, integration, tenant string) (Key, error) {
	conn, err := m.connectionSpec(integration)
	if err != nil {
		return Key{}, err
	}
	if conn.Obtain == "static" {
		return m.staticKey(integration, conn)
	}
	row, err := m.store.GetConnection(ctx, integration, tenant)
	if err != nil {
		return Key{}, err
	}
	switch row.State {
	case store.ConnectionNeedsReauth:
		return Key{}, ErrNeedsReauth
	case store.ConnectionRemoved:
		return Key{}, ErrRemoved
	}
	value, err := m.openKey(integration, row)
	if err != nil {
		return Key{}, err
	}
	return Key{Value: value, ExpiresAt: row.KeyExpiresAt, Scopes: row.Scopes, Kind: row.KeyKind, SiteAddress: textOr(row.SiteAddress)}, nil
}

// textOr is the text of a column that may be null, empty when it is.
func textOr(column *string) string {
	if column == nil {
		return ""
	}
	return *column
}

// openKey opens the key stored on a row. A row with none is ErrNoConnection; one that cannot be
// opened (an encryption key that is not available) is an error that names the row and never the key.
func (m *Manager) openKey(integration string, row *store.Connection) (string, error) {
	if row.KeySealed == nil || *row.KeySealed == "" {
		return "", ErrNoConnection
	}
	plain, err := m.cipher.Open(row.ID, PurposeKey, *row.KeySealed)
	if err != nil {
		return "", fmt.Errorf("integration %s connection %s: %w", integration, row.ID, err)
	}
	return string(plain), nil
}

func (m *Manager) connectionSpec(integration string) (spec.Connection, error) {
	set := m.set()
	if set == nil {
		return spec.Connection{}, ErrNotConfigured
	}
	it, ok := set.Integration(integration)
	if !ok || it.Connection == nil {
		return spec.Connection{}, ErrNotConfigured
	}
	return *it.Connection, nil
}

func (m *Manager) staticKey(integration string, conn spec.Connection) (Key, error) {
	if conn.Key == nil {
		return Key{}, fmt.Errorf("%w: integration %s is static but names no key", ErrNotConfigured, integration)
	}
	values, err := conn.Key.Values(m.secrets)
	if err != nil {
		return Key{}, fmt.Errorf("integration %s: %w", integration, err)
	}
	return Key{Value: values[0], Kind: conn.Obtain}, nil
}

// Has reports whether the tenant has a stored connection for the integration that was not removed.
// It satisfies events.Connected, the check made before an unsigned tenant is accepted. It reads the
// table only: a static key is not a stored connection, so it never makes a tenant known.
func (m *Manager) Has(ctx context.Context, integration, tenant string) (bool, error) {
	return m.store.HasConnection(ctx, integration, tenant)
}

// Save seals and stores a key for an integration and tenant, replacing any earlier one. The key and
// the optional renewal and event secrets are sealed against the row's id, so each is bound to its row.
func (m *Manager) Save(ctx context.Context, in SaveRequest) (*store.Connection, error) {
	row, err := m.put(ctx, in)
	if err == nil && m.connected != nil {
		m.connected(ctx, in.Integration, in.Tenant)
	}
	return row, err
}

func (m *Manager) put(ctx context.Context, in SaveRequest) (*store.Connection, error) {
	return m.store.PutConnection(ctx, store.PutConnection{
		Integration:      in.Integration,
		Tenant:           in.Tenant,
		KeyKind:          in.KeyKind,
		Scopes:           in.Scopes,
		KeyExpiresAt:     in.KeyExpiresAt,
		RenewalExpiresAt: in.RenewalExpiresAt,
		Pasted:           in.Pasted,
		Seal: func(rowID string) (store.Sealed, error) {
			return m.sealAll(rowID, in)
		},
	})
}

// SaveRequest is a key to store. Renewal is empty when the platform issued no renewal secret.
type SaveRequest struct {
	Integration      string
	Tenant           string
	KeyKind          string
	Scopes           []string
	Key              string
	Renewal          string
	KeyExpiresAt     *time.Time
	RenewalExpiresAt *time.Time
	// EventSecret signs the service's events. It and Pasted are set for a pasted key only.
	EventSecret string
	Pasted      *store.PastedDetails
}

func (m *Manager) sealAll(rowID string, in SaveRequest) (store.Sealed, error) {
	key, err := m.cipher.Seal(rowID, PurposeKey, []byte(in.Key))
	if err != nil {
		return store.Sealed{}, err
	}
	out := store.Sealed{Key: &key}
	if out.Renewal, err = m.sealOptional(rowID, PurposeRenewal, in.Renewal); err != nil {
		return store.Sealed{}, err
	}
	if out.EventSecret, err = m.sealOptional(rowID, PurposeEventSecret, in.EventSecret); err != nil {
		return store.Sealed{}, err
	}
	if id := m.cipher.KeyID(); id != "" {
		out.KeyID = &id
	}
	return out, nil
}

// sealOptional is nil when there is nothing to seal.
func (m *Manager) sealOptional(rowID, purpose, plain string) (*string, error) {
	if plain == "" {
		return nil, nil
	}
	sealed, err := m.cipher.Seal(rowID, purpose, []byte(plain))
	if err != nil {
		return nil, err
	}
	return &sealed, nil
}
