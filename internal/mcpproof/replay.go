package mcpproof

import (
	"sync"
	"time"
)

// DefaultReplayEntries bounds a ReplayCache made with NewReplayCache.
const DefaultReplayEntries = 50_000

// ReplayCache remembers the signatures of the proofs it has admitted until they could no longer verify
// (their timestamp plus MaxSkew), so a second use of the same proof is refused.
//
// It lives in memory in one process: with several gateway or control plane replicas each one has its
// own cache, so a replayed proof sent to a different replica is not caught. The body hash and the
// 60 second window still bound what such a replay can do. The cache is bounded: expired entries are
// evicted as it fills, and when it is full of live entries a new proof is refused (fail closed).
type ReplayCache struct {
	mu   sync.Mutex
	seen map[string]time.Time
	max  int
}

// NewReplayCache returns a cache holding at most max live entries (DefaultReplayEntries when max is
// not positive).
func NewReplayCache(max int) *ReplayCache {
	if max <= 0 {
		max = DefaultReplayEntries
	}
	return &ReplayCache{seen: make(map[string]time.Time), max: max}
}

// Admit records sig, which stays relevant until expires, and reports whether it is new. A signature
// seen before and not yet expired, or one that finds the cache full of live entries, is refused.
func (c *ReplayCache) Admit(sig string, expires, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if until, dup := c.seen[sig]; dup && now.Before(until) {
		return false
	}
	if len(c.seen) >= c.max {
		c.evict(now)
		if len(c.seen) >= c.max {
			return false
		}
	}
	c.seen[sig] = expires
	return true
}

func (c *ReplayCache) evict(now time.Time) {
	for sig, until := range c.seen {
		if !now.Before(until) {
			delete(c.seen, sig)
		}
	}
}
