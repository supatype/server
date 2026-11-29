package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// Bounds on the status check. It runs only after a gateway refused a
// connection, so it is rare, but a burst of calls to one paused project must not
// become a burst of calls to the control plane.
const (
	DefaultStatusTTL = 5 * time.Second
	statusTimeout    = 3 * time.Second
	statusMaxBody    = 4 << 10
	statusCacheLimit = 1024
	pausedStatus     = "paused"
)

// PausedChecker says whether a project is paused. It answers false when it does
// not know, so a failed check reads as an unreachable gateway and never as a
// paused project.
type PausedChecker interface {
	IsPaused(ctx context.Context, t Tenant) bool
}

// ControlPlaneStatus asks the control plane for a project's lifecycle status
// with the service's existing bearer, and keeps each answer for a few seconds.
// The route only reads: it never wakes a project.
type ControlPlaneStatus struct {
	// URLTemplate is the status URL with {tenant} where the project reference goes.
	URLTemplate string
	// Token is the bearer the control plane checks.
	Token string
	// Client defaults to a client with a short timeout.
	Client *http.Client
	// TTL is how long an answer is kept. Zero means DefaultStatusTTL.
	TTL time.Duration
	// Clock defaults to time.Now.
	Clock func() time.Time

	mu    sync.Mutex
	cache map[Tenant]statusEntry
}

type statusEntry struct {
	paused  bool
	expires time.Time
}

// IsPaused returns whether the control plane reports the project paused.
func (c *ControlPlaneStatus) IsPaused(ctx context.Context, t Tenant) bool {
	if c.URLTemplate == "" || c.Token == "" || !tenantRef.MatchString(string(t)) {
		return false
	}
	if paused, ok := c.cached(t); ok {
		return paused
	}
	paused := c.fetch(ctx, t)
	c.remember(t, paused)
	return paused
}

func (c *ControlPlaneStatus) now() time.Time {
	if c.Clock != nil {
		return c.Clock()
	}
	return time.Now()
}

func (c *ControlPlaneStatus) cached(t Tenant) (paused, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, found := c.cache[t]
	if !found || !c.now().Before(e.expires) {
		return false, false
	}
	return e.paused, true
}

func (c *ControlPlaneStatus) remember(t Tenant, paused bool) {
	ttl := c.TTL
	if ttl <= 0 {
		ttl = DefaultStatusTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil {
		c.cache = map[Tenant]statusEntry{}
	}
	now := c.now()
	if len(c.cache) >= statusCacheLimit {
		c.evictLocked(now)
	}
	c.cache[t] = statusEntry{paused: paused, expires: now.Add(ttl)}
}

// evictLocked drops expired entries, and arbitrary ones if that still leaves the cache at its limit.
func (c *ControlPlaneStatus) evictLocked(now time.Time) {
	for k, e := range c.cache {
		if !now.Before(e.expires) {
			delete(c.cache, k)
		}
	}
	for k := range c.cache {
		if len(c.cache) < statusCacheLimit {
			return
		}
		delete(c.cache, k)
	}
}

// fetch reads the status. Any failure is "not known to be paused".
func (c *ControlPlaneStatus) fetch(ctx context.Context, t Tenant) bool {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fillTemplate(c.URLTemplate, string(t)), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	client := c.Client
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var answer struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, statusMaxBody)).Decode(&answer); err != nil {
		return false
	}
	return answer.Status == pausedStatus
}
