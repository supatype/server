package cimd

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const maxCacheEntries = 1024

type cacheEntry struct {
	doc     *Document
	expires time.Time
}

// Resolver turns a client_id URL into its validated document, reusing a fetched document for the
// lifetime its HTTP cache headers gave (see CacheLifetime). A failed or invalid fetch is never
// cached.
type Resolver struct {
	fetcher Fetcher
	now     func() time.Time
	flight  singleflight.Group

	mu    sync.Mutex
	cache map[string]cacheEntry
}

// NewResolver returns a resolver that fetches with the production guard.
func NewResolver() *Resolver {
	return NewResolverWith(NewHTTPFetcher())
}

// NewResolverWith returns a resolver over any Fetcher.
func NewResolverWith(f Fetcher) *Resolver {
	return &Resolver{fetcher: f, now: time.Now, cache: map[string]cacheEntry{}}
}

// Resolve returns the document for clientIDURL.
func (r *Resolver) Resolve(ctx context.Context, clientIDURL string) (*Document, error) {
	if _, err := ValidateURL(clientIDURL); err != nil {
		return nil, invalid(err.Error())
	}
	if doc, ok := r.cached(clientIDURL); ok {
		return doc, nil
	}
	v, err, _ := r.flight.Do(clientIDURL, func() (any, error) {
		// The shared call must not die with the first caller's context.
		res, err := r.fetcher.Fetch(context.WithoutCancel(ctx), clientIDURL)
		if err != nil {
			return nil, err
		}
		r.store(clientIDURL, res)
		return res.Document, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*Document), nil
}

func (r *Resolver) cached(key string) (*Document, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.cache[key]
	if !ok {
		return nil, false
	}
	if !r.now().Before(e.expires) {
		delete(r.cache, key)
		return nil, false
	}
	return e.doc, true
}

func (r *Resolver) store(key string, res *Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.cache) >= maxCacheEntries {
		r.evictLocked()
	}
	r.cache[key] = cacheEntry{doc: res.Document, expires: r.now().Add(clampTTL(res.TTL))}
}

// evictLocked drops expired entries, and the soonest to expire if that frees nothing.
func (r *Resolver) evictLocked() {
	now := r.now()
	var oldestKey string
	var oldest time.Time
	for k, e := range r.cache {
		if !now.Before(e.expires) {
			delete(r.cache, k)
			continue
		}
		if oldestKey == "" || e.expires.Before(oldest) {
			oldestKey, oldest = k, e.expires
		}
	}
	if len(r.cache) >= maxCacheEntries && oldestKey != "" {
		delete(r.cache, oldestKey)
	}
}
