package models

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode"

	"github.com/gobuffalo/pop/v6"
	popslices "github.com/gobuffalo/pop/v6/slices"
	"github.com/gofrs/uuid"
	"github.com/pkg/errors"
	"github.com/supatype/server/internal/auth/storage"
)

const (
	// MCPAPIKeyPrefix starts every per-user app MCP key.
	MCPAPIKeyPrefix = "stmcp_"
	// mcpAPIKeyRandomLen is the number of base62 characters after the prefix.
	mcpAPIKeyRandomLen = 40
	// MaxMCPAPIKeyNameLen bounds the label a user gives a key.
	MaxMCPAPIKeyNameLen = 100

	base62Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

// MCPAPIKey is a per-user key for the app MCP. Only the SHA-256 hash of the key is stored.
type MCPAPIKey struct {
	ID         uuid.UUID        `json:"id" db:"id"`
	UserID     uuid.UUID        `json:"-" db:"user_id"`
	Name       string           `json:"name" db:"name"`
	KeyHash    []byte           `json:"-" db:"key_hash"`
	Scopes     popslices.String `json:"scopes" db:"scopes"`
	CreatedAt  time.Time        `json:"created_at" db:"created_at"`
	LastUsedAt *time.Time       `json:"last_used_at" db:"last_used_at"`
	RevokedAt  *time.Time       `json:"revoked_at,omitempty" db:"revoked_at"`
}

// TableName returns the table name for the MCPAPIKey model.
func (MCPAPIKey) TableName() string {
	return "mcp_api_keys"
}

// IsActive reports whether the key has not been revoked.
func (k *MCPAPIKey) IsActive() bool {
	return k.RevokedAt == nil
}

// GenerateMCPAPIKey makes a new key and the hash to store for it. The key is shown to the user once.
func GenerateMCPAPIKey() (key string, hash []byte, err error) {
	var b strings.Builder
	b.WriteString(MCPAPIKeyPrefix)
	max := big.NewInt(int64(len(base62Alphabet)))
	for i := 0; i < mcpAPIKeyRandomLen; i++ {
		n, err := rand.Int(rand.Reader, max) // uniform, no modulo bias
		if err != nil {
			return "", nil, errors.Wrap(err, "error generating MCP API key")
		}
		b.WriteByte(base62Alphabet[n.Int64()])
	}
	key = b.String()
	return key, HashMCPAPIKey(key), nil
}

// HashMCPAPIKey is the value stored in key_hash and looked up on exchange.
func HashMCPAPIKey(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

// IsMCPAPIKeyFormat reports whether key has the shape of a key, so a malformed one is refused
// before it costs a database lookup.
func IsMCPAPIKeyFormat(key string) bool {
	if len(key) != len(MCPAPIKeyPrefix)+mcpAPIKeyRandomLen || !strings.HasPrefix(key, MCPAPIKeyPrefix) {
		return false
	}
	for _, c := range key[len(MCPAPIKeyPrefix):] {
		if !strings.ContainsRune(base62Alphabet, c) {
			return false
		}
	}
	return true
}

// NormaliseMCPAPIKeyScopes checks the scopes asked for a key and returns them deduplicated in a
// fixed order. No scope means mcp:read, as for an OAuth request.
func NormaliseMCPAPIKeyScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return []string{ScopeMCPRead}, nil
	}
	wantRead, wantWrite := false, false
	for _, s := range scopes {
		switch s {
		case ScopeMCPRead:
			wantRead = true
		case ScopeMCPWrite:
			wantWrite = true
		default:
			return nil, fmt.Errorf("unsupported scope: %q", s)
		}
	}
	out := make([]string, 0, 2)
	if wantRead {
		out = append(out, ScopeMCPRead)
	}
	if wantWrite {
		out = append(out, ScopeMCPWrite)
	}
	return out, nil
}

// ValidateMCPAPIKeyName trims and checks the label for a key.
func ValidateMCPAPIKeyName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("name is required")
	}
	if len([]rune(name)) > MaxMCPAPIKeyNameLen {
		return "", fmt.Errorf("name must be at most %d characters", MaxMCPAPIKeyNameLen)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("name must not contain control characters")
		}
	}
	return name, nil
}

// NewMCPAPIKey builds the row for a key the user has just made.
func NewMCPAPIKey(userID uuid.UUID, name string, scopes []string, hash []byte) *MCPAPIKey {
	return &MCPAPIKey{
		ID:        uuid.Must(uuid.NewV4()),
		UserID:    userID,
		Name:      name,
		KeyHash:   hash,
		Scopes:    popslices.String(scopes),
		CreatedAt: time.Now().UTC(),
	}
}

// CreateMCPAPIKey stores a new key row.
func CreateMCPAPIKey(tx *storage.Connection, key *MCPAPIKey) error {
	if err := tx.Create(key); err != nil {
		return errors.Wrap(err, "error creating MCP API key")
	}
	return nil
}

// FindActiveMCPAPIKeysByUser lists a user's keys that have not been revoked, newest first.
func FindActiveMCPAPIKeysByUser(tx *storage.Connection, userID uuid.UUID) ([]*MCPAPIKey, error) {
	keys := []*MCPAPIKey{}
	if err := tx.Q().Where("user_id = ? AND revoked_at IS NULL", userID).Order("created_at desc").All(&keys); err != nil {
		return nil, errors.Wrap(err, "error finding MCP API keys")
	}
	return keys, nil
}

// FindActiveMCPAPIKeyByHash finds a key that has not been revoked, or nil when there is none.
func FindActiveMCPAPIKeyByHash(tx *storage.Connection, hash []byte) (*MCPAPIKey, error) {
	key := &MCPAPIKey{}
	if err := tx.Q().Where("key_hash = ? AND revoked_at IS NULL", hash).First(key); err != nil {
		if errors.Cause(err) == sql.ErrNoRows {
			return nil, nil
		}
		return nil, errors.Wrap(err, "error finding MCP API key")
	}
	return key, nil
}

// RevokeMCPAPIKey revokes one of a user's keys. It reports false when the user has no such active
// key, which covers a key that is someone else's, so an id cannot be probed across users.
func RevokeMCPAPIKey(tx *storage.Connection, userID, id uuid.UUID) (bool, error) {
	key := &MCPAPIKey{}
	if err := tx.Q().Where("id = ? AND user_id = ? AND revoked_at IS NULL", id, userID).First(key); err != nil {
		if errors.Cause(err) == sql.ErrNoRows {
			return false, nil
		}
		return false, errors.Wrap(err, "error finding MCP API key")
	}
	now := time.Now().UTC()
	key.RevokedAt = &now
	if err := tx.UpdateOnly(key, "revoked_at"); err != nil {
		return false, errors.Wrap(err, "error revoking MCP API key")
	}
	return true, nil
}

// TouchMCPAPIKey records that the key was just exchanged, for the user's key list.
func TouchMCPAPIKey(tx *storage.Connection, key *MCPAPIKey) error {
	now := time.Now().UTC()
	key.LastUsedAt = &now
	return tx.UpdateOnly(key, "last_used_at")
}

// MaxActiveMCPAPIKeysPerUser caps the keys one user can hold at once.
const MaxActiveMCPAPIKeysPerUser = 25

// CountActiveMCPAPIKeysByUser is how many keys the user has that have not been revoked.
func CountActiveMCPAPIKeysByUser(tx *storage.Connection, userID uuid.UUID) (int, error) {
	n, err := tx.Q().Where("user_id = ? AND revoked_at IS NULL", userID).Count(&MCPAPIKey{})
	if err != nil {
		return 0, errors.Wrap(err, "error counting MCP API keys")
	}
	return n, nil
}

// RevokeAllMCPAPIKeys revokes every active key the user holds. A key stands in for a sign-in that
// does not end when a session does, so whatever ends the user's sessions for a security reason (a new
// password, a global sign-out, an administrator's revocation) must end their keys too.
func RevokeAllMCPAPIKeys(tx *storage.Connection, userID uuid.UUID) error {
	table := (&pop.Model{Value: MCPAPIKey{}}).TableName()
	return tx.RawQuery("UPDATE "+table+" SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL", time.Now().UTC(), userID).Exec()
}
