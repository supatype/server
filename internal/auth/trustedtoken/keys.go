package trustedtoken

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"golang.org/x/sync/singleflight"

	"github.com/supatype/server/internal/utilities"
)

const (
	// FetchTimeout bounds one request for a key set.
	FetchTimeout = 5 * time.Second
	// MaxKeySetBytes caps the size of a key set. A real one is a few kilobytes.
	MaxKeySetBytes = 256 * 1024
	// KeyCacheTTL is how long a fetched key set is used without asking again.
	KeyCacheTTL = 10 * time.Minute
	// MinRefetchInterval is the shortest gap between two fetches of one address, so a stream of
	// tokens naming an unknown key id cannot turn into a stream of requests to the issuer.
	MinRefetchInterval = 30 * time.Second
	// MaxStale is how long an old key set still serves when the issuer cannot be reached.
	MaxStale = time.Hour
)

// Fetcher returns the body of a key set address. The default checks the address is https and does
// not lead to a private network, and caps time and size.
type Fetcher func(ctx context.Context, address string) ([]byte, error)

// FetchKeySet is the default Fetcher.
func FetchKeySet(ctx context.Context, address string) ([]byte, error) {
	resp, err := utilities.FetchURLWithTimeout(ctx, address, FetchTimeout)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readCapped(resp, MaxKeySetBytes)
}

// readCapped reads a successful response body of at most limit bytes.
func readCapped(resp *http.Response, limit int64) ([]byte, error) {
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("key set request answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("reading key set: %w", err)
	}
	if int64(len(body)) > limit {
		return nil, errors.New("key set is larger than the size cap")
	}
	return body, nil
}

// cachedSet is the state of one address. Its own lock guards the fields, and is never held while
// the address is being fetched.
type cachedSet struct {
	mu        sync.Mutex
	set       jwk.Set
	fetchedAt time.Time
	attempted time.Time
}

// KeyCache holds fetched key sets by address.
type KeyCache struct {
	mu      sync.Mutex // guards entries only, never held across a fetch
	fetch   Fetcher
	now     func() time.Time
	entries map[string]*cachedSet
	flight  singleflight.Group
}

// NewKeyCache builds a cache. A nil fetch or now takes the default.
func NewKeyCache(fetch Fetcher, now func() time.Time) *KeyCache {
	if fetch == nil {
		fetch = FetchKeySet
	}
	if now == nil {
		now = time.Now
	}
	return &KeyCache{fetch: fetch, now: now, entries: map[string]*cachedSet{}}
}

// Key returns the public key a token with this key id and algorithm is checked with. The address
// comes from the configured entry only.
func (c *KeyCache) Key(ctx context.Context, address, kid, alg string) (any, error) {
	set, err := c.keySet(ctx, address, kid)
	if err != nil {
		return nil, err
	}
	key, err := pick(set, kid)
	if err != nil {
		return nil, err
	}
	return usable(key, alg)
}

func (c *KeyCache) entry(address string) *cachedSet {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[address]
	if e == nil {
		e = &cachedSet{}
		c.entries[address] = e
	}
	return e
}

// keySet returns the cached set, fetching when it is missing, stale, or lacks the key id and the
// refetch interval allows. Callers asking for one address at the same time share one fetch, and a
// slow address never holds up another.
func (c *KeyCache) keySet(ctx context.Context, address, kid string) (jwk.Set, error) {
	e := c.entry(address)
	if set, ok := e.freshSet(c.now(), kid); ok {
		return set, nil
	}
	v, err, _ := c.flight.Do(address, func() (any, error) {
		return c.refresh(context.WithoutCancel(ctx), e, address, kid)
	})
	if err != nil {
		return nil, err
	}
	set, ok := v.(jwk.Set)
	if !ok {
		return nil, errors.New("no key set available")
	}
	return set, nil
}

func (e *cachedSet) freshSet(now time.Time, kid string) (jwk.Set, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.set != nil && now.Sub(e.fetchedAt) < KeyCacheTTL && hasKey(e.set, kid) {
		return e.set, true
	}
	return nil, false
}

// refresh fetches the address unless the cache can answer or the refetch interval says to wait.
// The entry's lock is held only to read and write its fields, not across the fetch.
func (c *KeyCache) refresh(ctx context.Context, e *cachedSet, address, kid string) (jwk.Set, error) {
	now := c.now()
	if set, ok := e.freshSet(now, kid); ok {
		return set, nil
	}
	e.mu.Lock()
	if now.Sub(e.attempted) < MinRefetchInterval {
		defer e.mu.Unlock()
		return servable(e, now)
	}
	e.attempted = now
	e.mu.Unlock()

	set, err := c.load(ctx, address)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		if s, serr := servable(e, now); serr == nil {
			return s, nil
		}
		return nil, err
	}
	e.set, e.fetchedAt = set, now
	return set, nil
}

func servable(e *cachedSet, now time.Time) (jwk.Set, error) {
	if e.set == nil || now.Sub(e.fetchedAt) > MaxStale {
		return nil, errors.New("no key set available")
	}
	return e.set, nil
}

func (c *KeyCache) load(ctx context.Context, address string) (jwk.Set, error) {
	body, err := c.fetch(ctx, address)
	if err != nil {
		return nil, err
	}
	set, err := jwk.Parse(body)
	if err != nil {
		return nil, fmt.Errorf("parsing key set: %w", err)
	}
	return set, nil
}

func hasKey(set jwk.Set, kid string) bool {
	if kid == "" {
		return set.Len() == 1
	}
	_, ok := set.LookupKeyID(kid)
	return ok
}

// pick chooses the key by id. A token with no key id is only accepted when the set holds exactly
// one key, so the choice is never a guess.
func pick(set jwk.Set, kid string) (jwk.Key, error) {
	if kid == "" {
		if set.Len() != 1 {
			return nil, errors.New("token has no key id and the key set holds several keys")
		}
		k, _ := set.Key(0)
		return k, nil
	}
	k, ok := set.LookupKeyID(kid)
	if !ok {
		return nil, errors.New("no key in the set has the token's key id")
	}
	return k, nil
}

// usable returns the key's public material when it fits the entry's algorithm. A symmetric key in
// a key set is never used, and a key that declares another algorithm or a non-signing use is
// refused, so the token cannot steer the entry onto a key type it did not choose.
func usable(key jwk.Key, alg string) (any, error) {
	if key.KeyType() == jwa.OctetSeq {
		return nil, errors.New("symmetric keys are not accepted from a key set")
	}
	if declared := key.Algorithm().String(); declared != "" && declared != alg {
		return nil, errors.New("key is for a different algorithm")
	}
	if use := key.KeyUsage(); use != "" && use != "sig" {
		return nil, errors.New("key is not a signature key")
	}
	var raw any
	if err := key.Raw(&raw); err != nil {
		return nil, fmt.Errorf("reading key: %w", err)
	}
	if !fitsAlg(raw, alg) {
		return nil, errors.New("key type does not fit the algorithm")
	}
	return raw, nil
}

// minRSABits is the smallest RSA modulus accepted.
const minRSABits = 2048

// ecCurves binds each ECDSA algorithm to the one curve it is defined for.
var ecCurves = map[string]elliptic.Curve{"ES256": elliptic.P256(), "ES384": elliptic.P384(), "ES512": elliptic.P521()}

func fitsAlg(raw any, alg string) bool {
	switch k := raw.(type) {
	case *rsa.PublicKey:
		return (strings.HasPrefix(alg, "RS") || strings.HasPrefix(alg, "PS")) && k.N.BitLen() >= minRSABits
	case *ecdsa.PublicKey:
		curve, ok := ecCurves[alg]
		return ok && k.Curve == curve
	case ed25519.PublicKey:
		return alg == "EdDSA"
	}
	return false
}
