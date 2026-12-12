package platformmcp

import (
	"sync"
	"time"
)

// The platform MCP holds no key that could check a token's signature, so a token's own claim that it
// may deploy is not believed when deciding how much body to read. A token is believed only after the
// control plane has answered a call made with it and named the signed-in user, and only for a short while.
const (
	// confirmedTTL is how long a control plane confirmation of a token counts.
	confirmedTTL = 5 * time.Minute
	// confirmedLimit caps the tokens remembered. Only tokens the control plane accepted are kept, so a
	// forged token never takes a place.
	confirmedLimit = 4096
)

// confirmedTokens remembers, by token hash, which tokens the control plane has recently accepted.
// The zero value and a nil pointer remember nothing.
type confirmedTokens struct {
	clock   func() time.Time
	mu      sync.Mutex
	expires map[string]time.Time
}

func newConfirmedTokens(clock func() time.Time) *confirmedTokens {
	return &confirmedTokens{clock: clock, expires: map[string]time.Time{}}
}

// confirm notes that the control plane accepted the token with this key.
func (c *confirmedTokens) confirm(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	if _, known := c.expires[key]; !known && len(c.expires) >= confirmedLimit {
		for k, exp := range c.expires {
			if !now.Before(exp) {
				delete(c.expires, k)
			}
		}
		if len(c.expires) >= confirmedLimit {
			return
		}
	}
	c.expires[key] = now.Add(confirmedTTL)
}

// forget drops the token with this key, as the control plane refused it.
func (c *confirmedTokens) forget(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.expires, key)
}

// isConfirmed is whether the control plane has accepted the token with this key within the TTL.
func (c *confirmedTokens) isConfirmed(key string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, ok := c.expires[key]
	return ok && c.clock().Before(exp)
}
