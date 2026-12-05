package keyspace

import (
	"context"
	"sync"
	"time"

	"github.com/supatype/server/internal/proxy"
	"golang.org/x/sync/singleflight"
)

// TenantManifestCache caches merged route manifests per tenant ref for managed
// mode when SUPATYPE_MANAGED_PROJECT_REF is not set (multi-tenant edge).
type TenantManifestCache struct {
	vk    Client
	ttl   time.Duration
	base  func() *proxy.RouteManifest
	sf    singleflight.Group
	mu    sync.Mutex
	byRef map[string]tenantManifestEntry
}

type tenantManifestEntry struct {
	m   *proxy.RouteManifest
	exp time.Time
}

// NewTenantManifestCache returns a cache. base must return a fresh clone or
// immutable manifest used as the file layer for each merge. ttl <= 0 defaults
// to 30s.
func NewTenantManifestCache(vk Client, ttl time.Duration, base func() *proxy.RouteManifest) *TenantManifestCache {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &TenantManifestCache{
		vk:    vk,
		ttl:   ttl,
		base:  base,
		byRef: make(map[string]tenantManifestEntry),
	}
}

// Get returns the merged manifest for ref, or base() when ref is empty.
func (c *TenantManifestCache) Get(ctx context.Context, ref string) (*proxy.RouteManifest, error) {
	if c == nil || c.vk == nil || ref == "" {
		return proxy.CloneRouteManifest(c.base()), nil
	}
	// The cache is read inside the flight, not before it: a request that read it just before
	// another's fetch stored the entry would otherwise start a second fetch.
	v, err, _ := c.sf.Do(ref, func() (any, error) {
		if m, ok := c.fresh(ref); ok {
			return m, nil
		}
		return c.load(ctx, ref)
	})
	if err != nil {
		return nil, err
	}
	return proxy.CloneRouteManifest(v.(*proxy.RouteManifest)), nil
}

// fresh is the cached manifest for ref while it has not expired. Get hands out a copy of it.
func (c *TenantManifestCache) fresh(ref string) (*proxy.RouteManifest, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.byRef[ref]; ok && time.Now().Before(e.exp) {
		return e.m, true
	}
	return nil, false
}

// load fetches and merges the manifest for ref and caches it.
func (c *TenantManifestCache) load(ctx context.Context, ref string) (*proxy.RouteManifest, error) {
	merged, err := LoadMergedManagedManifest(ctx, c.vk, ref, proxy.CloneRouteManifest(c.base()))
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.byRef[ref] = tenantManifestEntry{m: proxy.CloneRouteManifest(merged), exp: time.Now().Add(c.ttl)}
	c.mu.Unlock()
	return merged, nil
}

// Flush drops all cached entries (e.g. after local manifest file changes).
func (c *TenantManifestCache) Flush() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.byRef = make(map[string]tenantManifestEntry)
	c.mu.Unlock()
}
