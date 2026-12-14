package connections

import (
	"errors"
	"testing"

	"github.com/supatype/server/internal/conf"
)

// encryptionOn is a database encryption setting that switches sealing on with key id k1.
func encryptionOn() conf.DatabaseEncryptionConfiguration {
	key := testKey(7)
	return conf.DatabaseEncryptionConfiguration{
		Encrypt: true, EncryptionKeyID: "k1", EncryptionKey: key, DecryptionKeys: map[string]string{"k1": key},
	}
}

// A server that started with encryption off and had it switched on by a reload seals connection
// keys from then on, with no restart.
func TestFollowSwitchesSealingOn(t *testing.T) {
	c, err := NewCipherFromConfig(conf.DatabaseEncryptionConfiguration{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Seal(rowID, PurposeKey, []byte(plainKey)); !errors.Is(err, ErrEncryptionKeyMissing) {
		t.Fatalf("with encryption off Seal answered %v, want ErrEncryptionKeyMissing", err)
	}
	if err := c.Follow(encryptionOn()); err != nil {
		t.Fatal(err)
	}
	sealed, err := c.Seal(rowID, PurposeKey, []byte(plainKey))
	if err != nil {
		t.Fatalf("after Follow switched encryption on, Seal failed: %v", err)
	}
	if got, err := c.Open(rowID, PurposeKey, sealed); err != nil || string(got) != plainKey {
		t.Fatalf("Open after Follow = %q, %v", got, err)
	}
	if c.KeyID() != "k1" {
		t.Fatalf("KeyID = %q, want k1", c.KeyID())
	}
}

// A reload with settings the cipher cannot use is refused, and the keys that worked stay in place.
func TestFollowKeepsTheCurrentKeysOnABadSet(t *testing.T) {
	c, err := NewCipherFromConfig(encryptionOn())
	if err != nil {
		t.Fatal(err)
	}
	bad := encryptionOn()
	bad.DecryptionKeys = map[string]string{}
	if err := c.Follow(bad); err == nil {
		t.Fatal("Follow took a set whose key is missing from the decryption keys")
	}
	if _, err := c.Seal(rowID, PurposeKey, []byte(plainKey)); err != nil {
		t.Fatalf("after a refused Follow, Seal failed: %v", err)
	}
}
