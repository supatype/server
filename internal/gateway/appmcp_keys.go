package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gobuffalo/pop/v6"
	pkgerrors "github.com/pkg/errors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/origins"
)

// A per-user API key for the app MCP (Phase-15.6-App-MCP-Contract section 3). The auth server owns the
// table `auth.mcp_api_keys` and its migration; the gateway only looks keys up in it, by hash, to turn
// one into a short-lived app-resource token (POST /app-mcp/auth/key).

// mcpKeyPrefix starts every key the auth server issues.
const mcpKeyPrefix = "stmcp_"

// ErrMCPKeyNotFound is a key that is not stored, or is revoked. The two are one answer on purpose: a
// caller learns nothing about which keys exist.
var ErrMCPKeyNotFound = errors.New("gateway: no such MCP API key")

// MCPKey is what the gateway needs of a stored key.
type MCPKey struct {
	ID     string
	UserID string
	Scopes []string
	// Role, Email and AppMetadata are the key owner's, so the token a key is exchanged for carries what the
	// owner's own token does and the app's access rules read the same claims. Empty and nil when unknown.
	Role        string
	Email       string
	AppMetadata map[string]any
	// RevokedAt is set for a revoked key. A store that cannot return one (UseKey refuses it) leaves it nil.
	RevokedAt *time.Time
}

// MCPKeyStore is the key table, behind an interface so no test needs a database.
type MCPKeyStore interface {
	// UseKey records that the key with this SHA-256 hash was used at `at` and returns it. It returns
	// ErrMCPKeyNotFound for an unknown key and for a revoked one, and does not record a use for either.
	UseKey(ctx context.Context, hash []byte, at time.Time) (MCPKey, error)
}

// hashMCPKey is how a key is stored: the SHA-256 of the whole key string.
func hashMCPKey(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

// mcpKeyTable lets pop resolve the table name the way every other auth table is.
type mcpKeyTable struct{}

func (mcpKeyTable) TableName() string { return "mcp_api_keys" }

// DBMCPKeyStore is MCPKeyStore on the auth database, on the auth service's own connection.
type DBMCPKeyStore struct {
	DB *storage.Connection
}

type mcpKeyRow struct {
	ID          string  `db:"id"`
	UserID      string  `db:"user_id"`
	Scopes      string  `db:"scopes"`
	Role        *string `db:"role"`
	Email       *string `db:"email"`
	AppMetadata *string `db:"app_metadata"`
}

// UseKey updates last_used_at and reads the key and its owner in one statement. A revoked key, and one
// whose owner is deleted or banned, matches nothing, so such a key is never marked used and a revocation
// cannot be raced past.
func (s DBMCPKeyStore) UseKey(ctx context.Context, hash []byte, at time.Time) (MCPKey, error) {
	keys := (&pop.Model{Value: mcpKeyTable{}}).TableName()
	users := (&pop.Model{Value: models.User{}}).TableName()
	var row mcpKeyRow
	err := s.DB.WithContext(ctx).RawQuery(
		`with used as (update `+keys+` k set last_used_at = ? from `+users+` u `+
			`where k.key_hash = ? and k.revoked_at is null and u.id = k.user_id and u.deleted_at is null `+
			`and (u.banned_until is null or u.banned_until <= ?) `+
			`returning k.id, k.user_id, k.scopes, u.role, u.email, u.raw_app_meta_data) `+
			`select id::text as id, user_id::text as user_id, to_json(scopes)::text as scopes, `+
			`role::text as role, email::text as email, raw_app_meta_data::text as app_metadata from used`,
		at, hash, at,
	).First(&row)
	if err != nil {
		if pkgerrors.Cause(err) == sql.ErrNoRows {
			return MCPKey{}, ErrMCPKeyNotFound
		}
		return MCPKey{}, fmt.Errorf("gateway: use MCP API key: %w", err)
	}
	return row.key()
}

// key is the stored row as an MCPKey.
func (row mcpKeyRow) key() (MCPKey, error) {
	var scopes []string
	if err := json.Unmarshal([]byte(row.Scopes), &scopes); err != nil {
		return MCPKey{}, fmt.Errorf("gateway: MCP API key scopes: %w", err)
	}
	key := MCPKey{ID: row.ID, UserID: row.UserID, Scopes: scopes}
	if row.Role != nil {
		key.Role = *row.Role
	}
	if row.Email != nil {
		key.Email = *row.Email
	}
	if row.AppMetadata != nil {
		if err := json.Unmarshal([]byte(*row.AppMetadata), &key.AppMetadata); err != nil {
			return MCPKey{}, fmt.Errorf("gateway: MCP API key owner metadata: %w", err)
		}
	}
	return key, nil
}

// WithAppMCP gives the gateway what the app MCP needs from the auth server: the key table and the
// project issuer its tokens carry (the `iss` of a token, and the origin of a key-issued token's audience).
func WithAppMCP(keys MCPKeyStore, issuer string) DepsOption {
	return func(d *Deps) {
		d.MCPKeys = keys
		d.MCPIssuer = issuer
	}
}

// WithAppMCPHosts gives the gateway the project's allowed resources, the same list the auth server
// issues app MCP tokens for. The origin of each, and the issuer's origin, are the only ones an app
// audience may name.
func WithAppMCPHosts(resources []string) DepsOption {
	return func(d *Deps) { d.MCPHosts = resources }
}

// issuerOrigin is the origin of the project's issuer, "" when there is none.
func issuerOrigin(issuer string) string {
	o, _ := origins.Origin(issuer)
	return o
}
