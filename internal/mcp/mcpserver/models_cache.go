package mcpserver

import (
	"crypto/sha256"
	"sync"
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

type modelsEntry struct {
	models  map[string]proxy.ModelMeta
	expires time.Time
}

// ModelsCache keeps each caller's last /studio/models answer for a short time. Its entries are shared
// between requests and are never changed. The zero value is not usable: use NewModelsCache.
type ModelsCache struct {
	ttl   time.Duration
	clock func() time.Time

	mu      sync.Mutex
	entries map[modelsKey]modelsEntry
}

// NewModelsCache returns a cache that keeps answers for ttl, DefaultModelsTTL when ttl is not
// positive. A nil clock means time.Now.
func NewModelsCache(ttl time.Duration, clock func() time.Time) *ModelsCache {
	if ttl <= 0 {
		ttl = DefaultModelsTTL
	}
	if clock == nil {
		clock = time.Now
	}
	return &ModelsCache{ttl: ttl, clock: clock, entries: map[modelsKey]modelsEntry{}}
}

func keyFor(c Caller) modelsKey {
	return modelsKey{tenant: c.Tenant, gateway: c.Gateway, token: sha256.Sum256([]byte(c.Token))}
}

func (m *ModelsCache) get(c Caller) (map[string]proxy.ModelMeta, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[keyFor(c)]
	if !ok || !m.clock().Before(e.expires) {
		return nil, false
	}
	return e.models, true
}

func (m *ModelsCache) put(c Caller, models map[string]proxy.ModelMeta) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock()
	if len(m.entries) >= modelsCacheLimit {
		m.evictLocked(now)
	}
	m.entries[keyFor(c)] = modelsEntry{models: models, expires: now.Add(m.ttl)}
}

// evictLocked drops expired entries, and arbitrary ones if that still leaves the cache at its limit.
func (m *ModelsCache) evictLocked(now time.Time) {
	for k, e := range m.entries {
		if !now.Before(e.expires) {
			delete(m.entries, k)
		}
	}
	for k := range m.entries {
		if len(m.entries) < modelsCacheLimit {
			return
		}
		delete(m.entries, k)
	}
}
