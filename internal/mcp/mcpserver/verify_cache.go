package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"
)

// Bounds on the verify cache (Decision-MCP-Token-Check-Caching-2026-11-28). A fresh agent session
// makes three verifies before any tool runs, and a burst of tool calls one each. Every data call is
// checked again at the gateway against the live role, so an answer reused for a few seconds can only
// delay what the tool list shows and what the audit line says, never let a removed user reach data.
const (
	DefaultVerifyTTL = 10 * time.Second
	verifyCacheLimit = 1024
)

// verifyKey is whose verify an entry is: the project, its gateway, and hashes of the token and of
// the tenant headers. A hit needs the identical token bytes the gateway admitted, arriving with the
// identical Kong headers. Only hashes are held.
type verifyKey struct {
	surface Surface
	tenant  Tenant
	gateway string
	token   [sha256.Size]byte
	headers [sha256.Size]byte
}

func verifyKeyFor(id Identity) verifyKey {
	return verifyKey{
		surface: id.Surface, tenant: id.Tenant, gateway: id.Gateway,
		token: sha256.Sum256([]byte(id.Token)), headers: headersHash(id),
	}
}

// headersHash is a hash of the tenant headers in a fixed order.
func headersHash(id Identity) [sha256.Size]byte {
	names := make([]string, 0, len(id.TenantHeaders))
	for name := range id.TenantHeaders {
		names = append(names, name)
	}
	slices.Sort(names)
	var b strings.Builder
	for _, name := range names {
		b.WriteString(name + "\x00" + strings.Join(id.TenantHeaders[name], "\x00") + "\n")
	}
	return sha256.Sum256([]byte(b.String()))
}

// flightKey names one key in the singleflight group.
func (k verifyKey) flightKey() string {
	return string(k.surface) + "\n" + string(k.tenant) + "\n" + k.gateway + "\n" + hex.EncodeToString(k.token[:]) + "\n" + hex.EncodeToString(k.headers[:])
}

// CachingVerifier keeps the gateway's verified answers for a short time. Only a verified caller is
// kept: a refusal, a paused project or an unreachable gateway is asked again on the next request,
// so a grant or a recovered gateway is seen at once. An answer is never kept past the token's exp.
// Identical verifies in flight at once share one call.
type CachingVerifier struct {
	next    CallerVerifier
	ttl     time.Duration
	entries *ttlCache[verifyKey, Caller]
	flight  singleflight.Group
}

// NewCachingVerifier wraps next. ttl defaults to DefaultVerifyTTL when not positive; a nil clock
// means time.Now.
func NewCachingVerifier(next CallerVerifier, ttl time.Duration, clock func() time.Time) *CachingVerifier {
	if ttl <= 0 {
		ttl = DefaultVerifyTTL
	}
	return &CachingVerifier{next: next, ttl: ttl, entries: newTTLCache[verifyKey, Caller](verifyCacheLimit, clock)}
}

// Verify answers from the cache when it can, and asks next otherwise. A cached answer is returned
// with the identity of the request in hand.
func (v *CachingVerifier) Verify(ctx context.Context, id Identity) (Caller, error) {
	key := verifyKeyFor(id)
	if c, ok := v.entries.get(key); ok {
		return withIdentity(c, id), nil
	}
	got, err, _ := v.flight.Do(key.flightKey(), func() (any, error) {
		// Apart from this caller's cancellation, so one caller giving up does not fail the others
		// waiting on the same answer. The upstream's own timeout still bounds the call.
		c, err := v.next.Verify(context.WithoutCancel(ctx), id)
		if err == nil {
			v.entries.put(key, c, v.expiry(id))
		}
		return c, err
	})
	if err != nil {
		return Caller{}, err
	}
	caller, _ := got.(Caller)
	return withIdentity(caller, id), nil
}

// expiry is the TTL from now, or the token's exp when that is sooner. A token with no exp keeps
// nothing.
func (v *CachingVerifier) expiry(id Identity) time.Time {
	until := v.entries.now().Add(v.ttl)
	if id.Expires.Before(until) {
		return id.Expires
	}
	return until
}

func withIdentity(c Caller, id Identity) Caller {
	c.Identity = id
	return c
}
