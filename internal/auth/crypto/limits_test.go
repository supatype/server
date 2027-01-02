package crypto

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The cipher takes a nonce of one size only; a stored value with another is not an encrypted string.
func TestEncryptedStringNeedsTheCipherNonceSize(t *testing.T) {
	for _, size := range []int{1, 11, 13, 16} {
		es := EncryptedString{KeyID: "key", Algorithm: "aes-gcm-hkdf", Data: []byte("data"), Nonce: make([]byte, size)}
		require.False(t, es.IsValid(), "nonce of %d bytes", size)
	}
	es := EncryptedString{KeyID: "key", Algorithm: "aes-gcm-hkdf", Data: []byte("data"), Nonce: make([]byte, 12)}
	require.True(t, es.IsValid())
}

// A stored argon2 hash may only ask for a bounded amount of work.
func TestParseArgon2HashBoundsTheCost(t *testing.T) {
	const tail = "$c29tZXNhbHQ$c29tZWhhc2g"
	for _, params := range []string{
		"m=1048577,t=2,p=1", "m=65536,t=21,p=1", "m=65536,t=2,p=256", "m=65536,t=0,p=1", "m=65536,t=2,p=0",
	} {
		_, err := ParseArgon2Hash("$argon2id$v=19$" + params + tail)
		require.Error(t, err, params)
	}
	_, err := ParseArgon2Hash("$argon2id$v=19$m=1048576,t=20,p=255" + tail)
	require.NoError(t, err)
}
