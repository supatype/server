package mcpserver

import (
	"sync"
	"time"
)

// ttlCache keeps values for a while each, up to limit entries. Its values are shared between
// requests and must never be changed. It backs the models cache and the verify cache.
type ttlCache[K comparable, V any] struct {
	limit int
	clock func() time.Time

	mu      sync.Mutex
	entries map[K]ttlEntry[V]
}

type ttlEntry[V any] struct {
	value   V
	expires time.Time
}

// newTTLCache returns a cache of at most limit entries. A nil clock means time.Now.
func newTTLCache[K comparable, V any](limit int, clock func() time.Time) *ttlCache[K, V] {
	if clock == nil {
		clock = time.Now
	}
	return &ttlCache[K, V]{limit: limit, clock: clock, entries: map[K]ttlEntry[V]{}}
}

func (c *ttlCache[K, V]) now() time.Time { return c.clock() }

// get returns the value for k while it has not expired.
func (c *ttlCache[K, V]) get(k K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[k]
	if !ok || !c.clock().Before(e.expires) {
		var zero V
		return zero, false
	}
	return e.value, true
}

// put keeps v for k until expires. An expiry that is not in the future keeps nothing. Every put drops
// what has expired: a key that names a token is never asked for again once the token is replaced, so its
// entry would otherwise stay until the cache was full.
func (c *ttlCache[K, V]) put(k K, v V, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	if !now.Before(expires) {
		return
	}
	c.evictLocked(now)
	c.entries[k] = ttlEntry[V]{value: v, expires: expires}
}

// evictLocked drops expired entries, and arbitrary ones if that still leaves the cache at its limit.
func (c *ttlCache[K, V]) evictLocked(now time.Time) {
	for k, e := range c.entries {
		if !now.Before(e.expires) {
			delete(c.entries, k)
		}
	}
	for k := range c.entries {
		if len(c.entries) < c.limit {
			return
		}
		delete(c.entries, k)
	}
}

func (c *ttlCache[K, V]) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
