package mcpserver

import (
	"crypto/sha256"
	"time"

	"github.com/supatype/server/internal/proxy"
)

// Bounds on the model cache. An agent's turn reads the models several times (list_models, describe_model
// and every data tool resolves its model), and they change only on a push, so a few seconds of reuse
// saves the repeated downloads without showing a stale schema for long.
const (
	DefaultModelsTTL = 5 * time.Second
	modelsCacheLimit = 1024
)

// modelsKey is whose answer an entry is. The gateway admits a caller before it answers, so the token
// is part of the key: one caller's entry never serves another, and a token the gateway stops
// admitting stops being served within the TTL. Only a hash of the token is held.
type modelsKey struct {
	tenant  Tenant
	gateway string
	token   [sha256.Size]byte
}

// ModelsCache keeps each caller's last /studio/models answer for a short time. Its entries are shared
// between requests and are never changed. The zero value is not usable: use NewModelsCache.
type ModelsCache struct {
	ttl     time.Duration
	entries *ttlCache[modelsKey, map[string]proxy.ModelMeta]
}

// NewModelsCache returns a cache that keeps answers for ttl, DefaultModelsTTL when ttl is not
// positive. A nil clock means time.Now.
func NewModelsCache(ttl time.Duration, clock func() time.Time) *ModelsCache {
	if ttl <= 0 {
		ttl = DefaultModelsTTL
	}
	return &ModelsCache{ttl: ttl, entries: newTTLCache[modelsKey, map[string]proxy.ModelMeta](modelsCacheLimit, clock)}
}

func keyFor(c Caller) modelsKey {
	return modelsKey{tenant: c.Tenant, gateway: c.Gateway, token: sha256.Sum256([]byte(c.Token))}
}

func (m *ModelsCache) get(c Caller) (map[string]proxy.ModelMeta, bool) {
	return m.entries.get(keyFor(c))
}

func (m *ModelsCache) put(c Caller, models map[string]proxy.ModelMeta) {
	m.entries.put(keyFor(c), models, m.entries.now().Add(m.ttl))
}
