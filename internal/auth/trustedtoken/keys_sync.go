package trustedtoken

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strconv"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/conf"
)

// Sync tells the cache which entry list it now serves. When the list differs from the one it last
// served, every cached key set is dropped, so editing the trusted issuer configuration is a
// reliable way to force a refetch (after a key leak, say) and an address that is no longer
// configured is not kept. A list identical to the last one keeps the cache, so an unrelated
// configuration reload costs nothing.
func (c *KeyCache) Sync(entries conf.TrustedTokenIssuers) {
	fp := fingerprint(entries)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.synced && c.fingerprint == fp {
		return
	}
	dropped := len(c.entries)
	c.entries = map[string]*cachedSet{}
	if c.synced && dropped > 0 {
		logrus.WithField("key_sets_dropped", dropped).Info("trusted token issuers changed, cached key sets dropped")
	}
	c.fingerprint, c.synced = fp, true
}

// fingerprint is a digest of everything in the entry list, secrets included, so a changed secret
// counts as a change. Only the digest is kept, never the secrets.
func fingerprint(entries conf.TrustedTokenIssuers) string {
	h := sha256.New()
	for _, e := range entries {
		// MarshalJSON redacts the secret, so it is hashed separately.
		b, err := json.Marshal(e)
		if err != nil {
			b = []byte(err.Error())
		}
		writeField(h, b)
		writeField(h, []byte(e.Secret))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// writeField writes a length-prefixed field, so two lists cannot hash alike by shifting bytes
// between neighbouring fields.
func writeField(w io.Writer, b []byte) {
	_, _ = w.Write(strconv.AppendInt(nil, int64(len(b)), 10))
	_, _ = w.Write([]byte{':'})
	_, _ = w.Write(b)
}
