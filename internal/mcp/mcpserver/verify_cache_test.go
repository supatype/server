package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/supatype/server/internal/studioauth"
)

// countingVerifier answers every Verify with err, or a caller when err is nil, and counts calls.
// release, when set, holds each call until it is closed.
type countingVerifier struct {
	calls   atomic.Int32
	err     error
	release chan struct{}
	seen    sync.Map
}

func (v *countingVerifier) Verify(_ context.Context, id Identity) (Caller, error) {
	v.calls.Add(1)
	v.seen.Store(id.Token, true)
	if v.release != nil {
		<-v.release
	}
	if v.err != nil {
		return Caller{}, v.err
	}
	return Caller{Identity: id, Role: "admin", Perms: studioauth.StudioPermissions{Read: true}}, nil
}

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

func cacheIdentity(token string) Identity {
	return Identity{
		Project: projectOf(testTenant), Sub: "u1", Token: token,
		TenantHeaders: kongHeaders(testTenant), Expires: time.Unix(1_800_000_000, 0).Add(time.Hour),
	}
}

func newCacheRig(err error) (*countingVerifier, *fakeClock, *CachingVerifier) {
	next := &countingVerifier{err: err}
	clock := &fakeClock{now: time.Unix(1_800_000_000, 0)}
	return next, clock, NewCachingVerifier(next, 0, clock.Now)
}

func TestAVerifyIsReusedWithinTheTTL(t *testing.T) {
	next, clock, cv := newCacheRig(nil)
	for i := 0; i < 3; i++ {
		if _, err := cv.Verify(context.Background(), cacheIdentity("tok")); err != nil {
			t.Fatal(err)
		}
		clock.now = clock.now.Add(3 * time.Second)
	}
	if n := next.calls.Load(); n != 1 {
		t.Fatalf("gateway asked %d times within the TTL, want 1", n)
	}
}

func TestAVerifyIsAskedAgainAfterTheTTL(t *testing.T) {
	next, clock, cv := newCacheRig(nil)
	_, _ = cv.Verify(context.Background(), cacheIdentity("tok"))
	clock.now = clock.now.Add(DefaultVerifyTTL)
	_, _ = cv.Verify(context.Background(), cacheIdentity("tok"))
	if n := next.calls.Load(); n != 2 {
		t.Fatalf("gateway asked %d times across the TTL, want 2", n)
	}
}

func TestAVerifyIsNeverKeptPastTheTokensExpiry(t *testing.T) {
	next, clock, cv := newCacheRig(nil)
	id := cacheIdentity("tok")
	id.Expires = clock.now.Add(2 * time.Second)
	_, _ = cv.Verify(context.Background(), id)
	clock.now = clock.now.Add(2 * time.Second)
	_, _ = cv.Verify(context.Background(), id)
	if n := next.calls.Load(); n != 2 {
		t.Fatalf("gateway asked %d times, want 2: the entry outlived the token", n)
	}

	none := cacheIdentity("no-exp")
	none.Expires = time.Time{}
	_, _ = cv.Verify(context.Background(), none)
	_, _ = cv.Verify(context.Background(), none)
	if n := next.calls.Load(); n != 4 {
		t.Fatalf("gateway asked %d times, want 4: a token with no expiry is never cached", n)
	}
}

func TestAFailedVerifyIsNotCached(t *testing.T) {
	for _, err := range []error{ErrTokenRefused, ErrNotMember, ErrGatewayUnavailable, ErrProjectPaused} {
		next, _, cv := newCacheRig(err)
		for i := 0; i < 2; i++ {
			if _, got := cv.Verify(context.Background(), cacheIdentity("tok")); !errors.Is(got, err) {
				t.Fatalf("%v: got %v", err, got)
			}
		}
		if n := next.calls.Load(); n != 2 {
			t.Errorf("%v: gateway asked %d times, want 2", err, n)
		}
	}
}

func TestADifferentCallerMisses(t *testing.T) {
	next, _, cv := newCacheRig(nil)
	_, _ = cv.Verify(context.Background(), cacheIdentity("tok"))

	other := cacheIdentity("other-token")
	tenant := cacheIdentity("tok")
	tenant.Project = projectOf(otherTenant)
	headers := cacheIdentity("tok")
	headers.TenantHeaders = kongHeaders(testTenant)
	headers.TenantHeaders.Set("X-Supatype-Tenant-Sig", "different")
	for _, id := range []Identity{other, tenant, headers} {
		_, _ = cv.Verify(context.Background(), id)
	}
	if n := next.calls.Load(); n != 4 {
		t.Fatalf("gateway asked %d times, want 4: one per distinct caller", n)
	}
}

// A hit answers for the request in hand: its own identity, not the one the entry was made from.
func TestAHitCarriesTheCurrentIdentity(t *testing.T) {
	_, _, cv := newCacheRig(nil)
	_, _ = cv.Verify(context.Background(), cacheIdentity("tok"))
	id := cacheIdentity("tok")
	id.ClientID = "second-request"
	got, err := cv.Verify(context.Background(), id)
	if err != nil || got.ClientID != "second-request" || got.Role != "admin" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestConcurrentVerifiesShareOneCall(t *testing.T) {
	next, _, cv := newCacheRig(nil)
	next.release = make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = cv.Verify(context.Background(), cacheIdentity("tok"))
		}()
	}
	for next.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(next.release)
	wg.Wait()
	if n := next.calls.Load(); n != 1 {
		t.Fatalf("gateway asked %d times for 8 concurrent identical verifies, want 1", n)
	}
}

func TestTheVerifyCacheStaysBounded(t *testing.T) {
	_, _, cv := newCacheRig(nil)
	for i := 0; i < verifyCacheLimit*2; i++ {
		_, _ = cv.Verify(context.Background(), cacheIdentity(fmt.Sprintf("tok-%d", i)))
	}
	if n := cv.entries.size(); n > verifyCacheLimit {
		t.Fatalf("%d entries, want at most %d", n, verifyCacheLimit)
	}
}

// The key holds hashes only: no token text, so a dump of the cache shows no credential.
func TestTheVerifyCacheHoldsNoTokenText(t *testing.T) {
	key := verifyKeyFor(cacheIdentity("secret-token-text"))
	if strings.Contains(fmt.Sprintf("%v %+v %#v", key, key, key), "secret-token-text") {
		t.Fatalf("key %v carries the token", key)
	}
	_ = http.Header{}
}
