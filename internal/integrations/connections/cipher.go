// Package connections holds the keys an integration's outside service issued to this project: it
// seals them for storage, reads them back, and answers whether a tenant has one.
package connections

import (
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/supatype/server/internal/auth/crypto"
	"github.com/supatype/server/internal/conf"
)

// ErrEncryptionKeyMissing is returned when a stored value was wrapped with a key id that is not in
// the decryption list. Handlers answer it as 503 encryption_key_missing.
var ErrEncryptionKeyMissing = errors.New("connections: encryption key is not available")

// The purposes a row's secrets are sealed for. Each is part of the per-row HKDF id, so a sealed key
// cannot be moved into the renewal column or onto another row.
const (
	PurposeKey         = "key"
	PurposeRenewal     = "renewal"
	PurposeEventSecret = "event-secret"
)

// Cipher wraps and unwraps stored secrets with the server's database encryption settings
// (SUPATYPE_SECURITY_DB_ENCRYPTION_*), through the same crypto.EncryptedString path the MFA secrets
// use. It holds no key set of its own.
//
// Reads follow the existing pattern for MFA secrets; writes are stricter, as the contract says:
//   - encryption on: Seal wraps with the current key id and key.
//   - encryption off: Seal refuses with ErrEncryptionKeyMissing and nothing is stored plain.
//   - Open accepts a plain value or a wrapped one either way, so switching on or off breaks no read.
//     A wrapped value needs its key id in the decryption list, on or off.
//   - a value is re-wrapped only when it is written.
//
// The settings can change while the server runs: the configuration reloader hands each new set to
// Follow, which swaps the key set in place. Every holder of the cipher sees the change at once.
type Cipher struct {
	keys atomic.Pointer[cipherKeys]
}

// cipherKeys is one set of database encryption settings. A Seal or an Open reads one set whole, so
// a swap never pairs one set's key id with another set's key.
type cipherKeys struct {
	keyID   string
	key     string
	decrypt map[string]string
}

// NewCipher builds a cipher from the database encryption settings. keyID and key are the current
// encryption key (both empty when encryption is off) and decrypt lists every key a stored value may
// have been wrapped with, by id. The list is kept when encryption is off, so wrapped rows stay
// readable. A key that cannot wrap is refused here, not on first use.
func NewCipher(keyID, key string, decrypt map[string]string) (*Cipher, error) {
	keys, err := newCipherKeys(keyID, key, decrypt)
	if err != nil {
		return nil, err
	}
	c := &Cipher{}
	c.keys.Store(keys)
	return c, nil
}

func newCipherKeys(keyID, key string, decrypt map[string]string) (*cipherKeys, error) {
	k := &cipherKeys{keyID: keyID, key: key, decrypt: make(map[string]string, len(decrypt))}
	for id, v := range decrypt {
		k.decrypt[id] = v
	}
	if keyID == "" && key == "" {
		return k, nil
	}
	if keyID == "" || key == "" {
		return nil, errors.New("connections: encryption needs both a key id and a key")
	}
	if k.decrypt[keyID] == "" {
		return nil, fmt.Errorf("connections: encryption key %q must also be in the decryption keys", keyID)
	}
	if _, err := crypto.NewEncryptedString("probe", []byte("probe"), keyID, key); err != nil {
		return nil, fmt.Errorf("connections: encryption key %q is not usable: %w", keyID, err)
	}
	return k, nil
}

// keysFromConfig reads the settings the server loaded. With Encrypt false the current key is
// ignored (as the MFA path ignores it) and only the decryption list is kept.
func keysFromConfig(cfg conf.DatabaseEncryptionConfiguration) (*cipherKeys, error) {
	if !cfg.Encrypt {
		return newCipherKeys("", "", cfg.DecryptionKeys)
	}
	return newCipherKeys(cfg.EncryptionKeyID, cfg.EncryptionKey, cfg.DecryptionKeys)
}

// NewCipherFromConfig builds a cipher from the settings the server already loaded.
func NewCipherFromConfig(cfg conf.DatabaseEncryptionConfiguration) (*Cipher, error) {
	keys, err := keysFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	c := &Cipher{}
	c.keys.Store(keys)
	return c, nil
}

// Follow switches the cipher to a new set of settings, as the server's configuration reloader
// loaded them. A set that cannot be used is refused and the cipher keeps the one it had, so a bad
// edit never stops keys that work today from being read or written.
func (c *Cipher) Follow(cfg conf.DatabaseEncryptionConfiguration) error {
	keys, err := keysFromConfig(cfg)
	if err != nil {
		return err
	}
	c.keys.Store(keys)
	return nil
}

// Enabled reports whether Seal wraps.
func (c *Cipher) Enabled() bool { return c.keys.Load().keyID != "" }

// KeyID is the id of the key Seal wraps with, empty when encryption is off.
func (c *Cipher) KeyID() string { return c.keys.Load().keyID }

func hkdfID(rowID, purpose string) string { return rowID + ":" + purpose }

// Seal returns the wrapped value to store for plain. With encryption off it refuses with
// ErrEncryptionKeyMissing: a connection key is an access key to an outside service and is never
// stored plain.
func (c *Cipher) Seal(rowID, purpose string, plain []byte) (string, error) {
	keys := c.keys.Load()
	if keys.keyID == "" {
		return "", fmt.Errorf("%w: encryption is off, so a connection key cannot be stored", ErrEncryptionKeyMissing)
	}
	es, err := crypto.NewEncryptedString(hkdfID(rowID, purpose), plain, keys.keyID, keys.key)
	if err != nil {
		return "", fmt.Errorf("connections: seal %s: %w", purpose, err)
	}
	return es.String(), nil
}

// Open returns the secret behind a stored value. A value that is not wrapped is returned as is. A
// wrapped one is decrypted with the key named by its own key id, which must be in the decryption
// list: otherwise the error is ErrEncryptionKeyMissing and names the id, never the key.
func (c *Cipher) Open(rowID, purpose, sealed string) ([]byte, error) {
	es := crypto.ParseEncryptedString(sealed)
	if es == nil {
		return []byte(sealed), nil
	}
	decrypt := c.keys.Load().decrypt
	if decrypt[es.KeyID] == "" {
		return nil, fmt.Errorf("%w: key id %q is not in the decryption keys", ErrEncryptionKeyMissing, es.KeyID)
	}
	plain, err := es.Decrypt(hkdfID(rowID, purpose), decrypt)
	if err != nil {
		return nil, fmt.Errorf("connections: open %s with key id %q: %w", purpose, es.KeyID, err)
	}
	return plain, nil
}
