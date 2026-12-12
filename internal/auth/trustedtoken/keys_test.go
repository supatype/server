package trustedtoken

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/conf"
)

type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

func verifierWith(keys *fakeKeys, clock *testClock) *Verifier {
	return NewVerifier(NewKeyCache(keys.fetch, clock.now), clock.now)
}

func TestVerifyWithPublicKeys(t *testing.T) {
	rsaPriv, ecPriv, edPriv := rsaKey(t), ecKey(t), edKey(t)
	cases := []struct {
		name   string
		alg    string
		method jwt.SigningMethod
		signer any
		public any
	}{
		{"RS256", "RS256", jwt.SigningMethodRS256, rsaPriv, &rsaPriv.PublicKey},
		{"PS256", "PS256", jwt.SigningMethodPS256, rsaPriv, &rsaPriv.PublicKey},
		{"ES256", "ES256", jwt.SigningMethodES256, ecPriv, &ecPriv.PublicKey},
		{"EdDSA", "EdDSA", jwt.SigningMethodEdDSA, edPriv, edPriv.Public()},
	}
	for _, tc := range cases {
		keys := &fakeKeys{body: keySetBody(t, publicJWK(t, tc.public, "k1", tc.alg))}
		v := verifierWith(keys, &testClock{testNow})
		tok := signWith(t, tc.method, tc.signer, goodClaims(), map[string]any{"kid": "k1"})
		res, err := v.Verify(context.Background(), conf.TrustedTokenIssuers{jwksEntry(tc.alg)}, tok)
		require.NoError(t, err, tc.name)
		require.Equal(t, "acme.example.com|user-1", res.Subject, tc.name)
	}
}

func TestVerifyRefusesATokenSignedByAKeyNotInTheSet(t *testing.T) {
	trusted, stranger := rsaKey(t), rsaKey(t)
	keys := &fakeKeys{body: keySetBody(t, publicJWK(t, &trusted.PublicKey, "k1", "RS256"))}
	v := verifierWith(keys, &testClock{testNow})

	tok := signWith(t, jwt.SigningMethodRS256, stranger, goodClaims(), map[string]any{"kid": "k1"})
	_, err := v.Verify(context.Background(), conf.TrustedTokenIssuers{jwksEntry("RS256")}, tok)
	require.Equal(t, ReasonSignature, reasonOf(t, err))

	tok = signWith(t, jwt.SigningMethodRS256, stranger, goodClaims(), map[string]any{"kid": "unknown"})
	_, err = v.Verify(context.Background(), conf.TrustedTokenIssuers{jwksEntry("RS256")}, tok)
	require.Equal(t, ReasonKey, reasonOf(t, err))
}

func TestVerifyRefusesKeysThatDoNotFitTheEntry(t *testing.T) {
	rsaPriv, ecPriv := rsaKey(t), ecKey(t)
	secretKey, err := jwk.FromRaw([]byte(testSecret))
	require.NoError(t, err)
	require.NoError(t, secretKey.Set(jwk.KeyIDKey, "k1"))

	signUse := publicJWK(t, &rsaPriv.PublicKey, "k1", "RS256")
	require.NoError(t, signUse.Set(jwk.KeyUsageKey, "enc"))

	cases := map[string]struct {
		key  jwk.Key
		alg  string
		sign func() string
	}{
		"symmetric key in the set": {secretKey, "RS256", func() string {
			return signWith(t, jwt.SigningMethodRS256, rsaPriv, goodClaims(), map[string]any{"kid": "k1"})
		}},
		"rsa key for an ES256 entry": {publicJWK(t, &rsaPriv.PublicKey, "k1", ""), "ES256", func() string {
			return signWith(t, jwt.SigningMethodES256, ecPriv, goodClaims(), map[string]any{"kid": "k1"})
		}},
		"key declares another algorithm": {publicJWK(t, &rsaPriv.PublicKey, "k1", "RS512"), "RS256", func() string {
			return signWith(t, jwt.SigningMethodRS256, rsaPriv, goodClaims(), map[string]any{"kid": "k1"})
		}},
		"key is for encryption": {signUse, "RS256", func() string {
			return signWith(t, jwt.SigningMethodRS256, rsaPriv, goodClaims(), map[string]any{"kid": "k1"})
		}},
	}
	for name, tc := range cases {
		keys := &fakeKeys{body: keySetBody(t, tc.key)}
		v := verifierWith(keys, &testClock{testNow})
		_, err := v.Verify(context.Background(), conf.TrustedTokenIssuers{jwksEntry(tc.alg)}, tc.sign())
		require.Equal(t, ReasonKey, reasonOf(t, err), name)
	}
}

func TestVerifyWithoutAKeyIdNeedsExactlyOneKey(t *testing.T) {
	a, b := rsaKey(t), rsaKey(t)
	one := &fakeKeys{body: keySetBody(t, publicJWK(t, &a.PublicKey, "a", "RS256"))}
	tok := signWith(t, jwt.SigningMethodRS256, a, goodClaims(), nil)
	_, err := verifierWith(one, &testClock{testNow}).Verify(context.Background(), conf.TrustedTokenIssuers{jwksEntry("RS256")}, tok)
	require.NoError(t, err)

	two := &fakeKeys{body: keySetBody(t, publicJWK(t, &a.PublicKey, "a", "RS256"), publicJWK(t, &b.PublicKey, "b", "RS256"))}
	_, err = verifierWith(two, &testClock{testNow}).Verify(context.Background(), conf.TrustedTokenIssuers{jwksEntry("RS256")}, tok)
	require.Equal(t, ReasonKey, reasonOf(t, err))
}

func TestKeyCacheServesFromCacheAndLimitsRefetches(t *testing.T) {
	a, b := rsaKey(t), rsaKey(t)
	keys := &fakeKeys{body: keySetBody(t, publicJWK(t, &a.PublicKey, "a", "RS256"))}
	clock := &testClock{testNow}
	cache := NewKeyCache(keys.fetch, clock.now)
	ctx := context.Background()
	url := "https://keys.example.com/jwks.json"

	_, err := cache.Key(ctx, url, "a", "RS256")
	require.NoError(t, err)
	_, err = cache.Key(ctx, url, "a", "RS256")
	require.NoError(t, err)
	require.Equal(t, 1, keys.calls, "a known key is served from the cache")

	keys.body = keySetBody(t, publicJWK(t, &a.PublicKey, "a", "RS256"), publicJWK(t, &b.PublicKey, "b", "RS256"))
	_, err = cache.Key(ctx, url, "b", "RS256")
	require.Error(t, err, "an unknown key id does not refetch inside the minimum interval")
	require.Equal(t, 1, keys.calls)

	clock.t = clock.t.Add(MinRefetchInterval + time.Second)
	_, err = cache.Key(ctx, url, "b", "RS256")
	require.NoError(t, err, "after the interval a rotated key is found")
	require.Equal(t, 2, keys.calls)

	clock.t = clock.t.Add(KeyCacheTTL + time.Second)
	_, err = cache.Key(ctx, url, "a", "RS256")
	require.NoError(t, err)
	require.Equal(t, 3, keys.calls, "an expired set is fetched again")
}

func TestKeyCacheKeepsServingAnOldSetWhenTheIssuerIsDown(t *testing.T) {
	a := rsaKey(t)
	keys := &fakeKeys{body: keySetBody(t, publicJWK(t, &a.PublicKey, "a", "RS256"))}
	clock := &testClock{testNow}
	cache := NewKeyCache(keys.fetch, clock.now)
	ctx := context.Background()
	url := "https://keys.example.com/jwks.json"

	_, err := cache.Key(ctx, url, "a", "RS256")
	require.NoError(t, err)

	keys.err = errors.New("issuer unreachable")
	clock.t = clock.t.Add(KeyCacheTTL + time.Second)
	_, err = cache.Key(ctx, url, "a", "RS256")
	require.NoError(t, err, "a recent set still serves")

	clock.t = clock.t.Add(MaxStale + time.Minute)
	_, err = cache.Key(ctx, url, "a", "RS256")
	require.Error(t, err, "a set older than the stale limit does not")
}

func TestKeyCacheRefusesWithNothingCachedAndNoIssuer(t *testing.T) {
	keys := &fakeKeys{err: errors.New("issuer unreachable")}
	cache := NewKeyCache(keys.fetch, fixedNow)
	_, err := cache.Key(context.Background(), "https://keys.example.com/jwks.json", "a", "RS256")
	require.Error(t, err)
	_, err = cache.Key(context.Background(), "https://keys.example.com/jwks.json", "a", "RS256")
	require.Error(t, err)
	require.Equal(t, 1, keys.calls, "failed fetches are spaced by the minimum interval too")
}

func TestKeyCacheRefusesAnUnparsableKeySet(t *testing.T) {
	keys := &fakeKeys{body: []byte("<html>not keys</html>")}
	_, err := NewKeyCache(keys.fetch, fixedNow).Key(context.Background(), "https://keys.example.com/jwks.json", "a", "RS256")
	require.Error(t, err)
}

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func TestReadCappedEnforcesTheSizeLimit(t *testing.T) {
	body, err := readCapped(response(http.StatusOK, strings.Repeat("a", 100)), 100)
	require.NoError(t, err)
	require.Len(t, body, 100)

	_, err = readCapped(response(http.StatusOK, strings.Repeat("a", 101)), 100)
	require.Error(t, err, "one byte over the cap is refused")

	_, err = readCapped(response(http.StatusInternalServerError, "{}"), 100)
	require.Error(t, err, "a failing status is refused")
}

func TestFetchKeySetRefusesAddressesItMustNotReach(t *testing.T) {
	for name, address := range map[string]string{
		"plain http":        "http://keys.example.com/jwks.json",
		"localhost":         "https://localhost/jwks.json",
		"loopback":          "https://127.0.0.1/jwks.json",
		"private network":   "https://10.0.0.5/jwks.json",
		"metadata endpoint": "https://169.254.169.254/latest/meta-data",
		"no host":           "https:///jwks.json",
		"not an address":    "keys",
	} {
		_, err := FetchKeySet(context.Background(), address)
		require.Error(t, err, name)
	}
}

func TestKeyFetchLimitsAreTight(t *testing.T) {
	require.LessOrEqual(t, FetchTimeout, 10*time.Second)
	require.LessOrEqual(t, int64(MaxKeySetBytes), int64(1<<20))
	require.GreaterOrEqual(t, MinRefetchInterval, 10*time.Second)
}

func ecKeyOn(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(curve, rand.Reader)
	require.NoError(t, err)
	return k
}

func TestVerifyBindsEachECDSAAlgorithmToItsCurve(t *testing.T) {
	p256, p384, p521 := ecKeyOn(t, elliptic.P256()), ecKeyOn(t, elliptic.P384()), ecKeyOn(t, elliptic.P521())
	methods := map[string]jwt.SigningMethod{"ES256": jwt.SigningMethodES256, "ES384": jwt.SigningMethodES384, "ES512": jwt.SigningMethodES512}
	signers := map[string]*ecdsa.PrivateKey{"ES256": p256, "ES384": p384, "ES512": p521}

	for alg, signer := range signers {
		keys := &fakeKeys{body: keySetBody(t, publicJWK(t, &signer.PublicKey, "k1", alg))}
		tok := signWith(t, methods[alg], signer, goodClaims(), map[string]any{"kid": "k1"})
		_, err := verifierWith(keys, &testClock{testNow}).Verify(context.Background(), conf.TrustedTokenIssuers{jwksEntry(alg)}, tok)
		require.NoError(t, err, alg+" on its own curve")
	}

	wrong := map[string]*ecdsa.PrivateKey{"ES256": p384, "ES384": p256, "ES512": p384}
	for alg, inSet := range wrong {
		keys := &fakeKeys{body: keySetBody(t, publicJWK(t, &inSet.PublicKey, "k1", ""))}
		tok := signWith(t, methods[alg], signers[alg], goodClaims(), map[string]any{"kid": "k1"})
		_, err := verifierWith(keys, &testClock{testNow}).Verify(context.Background(), conf.TrustedTokenIssuers{jwksEntry(alg)}, tok)
		require.Equal(t, ReasonKey, reasonOf(t, err), alg+" with a key on another curve")
	}
}

func TestVerifyRefusesAnRSAKeyUnder2048Bits(t *testing.T) {
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)
	keys := &fakeKeys{body: keySetBody(t, publicJWK(t, &small.PublicKey, "k1", "RS256"))}
	tok := signWith(t, jwt.SigningMethodRS256, small, goodClaims(), map[string]any{"kid": "k1"})
	_, err = verifierWith(keys, &testClock{testNow}).Verify(context.Background(), conf.TrustedTokenIssuers{jwksEntry("RS256")}, tok)
	require.Equal(t, ReasonKey, reasonOf(t, err))

	big := rsaKey(t)
	keys = &fakeKeys{body: keySetBody(t, publicJWK(t, &big.PublicKey, "k1", "RS256"))}
	tok = signWith(t, jwt.SigningMethodRS256, big, goodClaims(), map[string]any{"kid": "k1"})
	_, err = verifierWith(keys, &testClock{testNow}).Verify(context.Background(), conf.TrustedTokenIssuers{jwksEntry("RS256")}, tok)
	require.NoError(t, err, "2048 bits is accepted")
}

// gatedFetcher serves one body per address. A fetch of a gated address waits until it is released.
type gatedFetcher struct {
	bodies  map[string][]byte
	gates   map[string]chan struct{}
	entered map[string]chan struct{}
	calls   map[string]*atomic.Int32
}

func newGatedFetcher(bodies map[string][]byte, gated ...string) *gatedFetcher {
	g := &gatedFetcher{
		bodies:  bodies,
		gates:   map[string]chan struct{}{},
		entered: map[string]chan struct{}{},
		calls:   map[string]*atomic.Int32{},
	}
	for address := range bodies {
		g.calls[address] = &atomic.Int32{}
		g.entered[address] = make(chan struct{}, 16)
	}
	for _, address := range gated {
		g.gates[address] = make(chan struct{})
	}
	return g
}

func (g *gatedFetcher) fetch(ctx context.Context, address string) ([]byte, error) {
	g.calls[address].Add(1)
	g.entered[address] <- struct{}{}
	if gate, ok := g.gates[address]; ok {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return g.bodies[address], nil
}

func TestKeyCacheSlowFetchOfOneAddressDoesNotBlockAnother(t *testing.T) {
	a, b := rsaKey(t), rsaKey(t)
	slow, quick := "https://slow.example.com/jwks.json", "https://quick.example.com/jwks.json"
	fetcher := newGatedFetcher(map[string][]byte{
		slow:  keySetBody(t, publicJWK(t, &a.PublicKey, "a", "RS256")),
		quick: keySetBody(t, publicJWK(t, &b.PublicKey, "b", "RS256")),
	}, slow)
	cache := NewKeyCache(fetcher.fetch, fixedNow)

	slowDone := make(chan error, 1)
	go func() {
		_, err := cache.Key(context.Background(), slow, "a", "RS256")
		slowDone <- err
	}()
	<-fetcher.entered[slow]

	quickDone := make(chan error, 1)
	go func() {
		_, err := cache.Key(context.Background(), quick, "b", "RS256")
		quickDone <- err
	}()
	select {
	case err := <-quickDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("a fetch of another address was held up by the slow one")
	}

	close(fetcher.gates[slow])
	require.NoError(t, <-slowDone)
}

func TestKeyCacheSharesOneFetchBetweenCallersOfOneAddress(t *testing.T) {
	a := rsaKey(t)
	address := "https://keys.example.com/jwks.json"
	fetcher := newGatedFetcher(map[string][]byte{
		address: keySetBody(t, publicJWK(t, &a.PublicKey, "a", "RS256")),
	}, address)
	cache := NewKeyCache(fetcher.fetch, fixedNow)

	const callers = 8
	results := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			_, err := cache.Key(context.Background(), address, "a", "RS256")
			results <- err
		}()
	}
	<-fetcher.entered[address]
	time.Sleep(50 * time.Millisecond)
	close(fetcher.gates[address])
	for i := 0; i < callers; i++ {
		require.NoError(t, <-results)
	}
	require.Equal(t, int32(1), fetcher.calls[address].Load(), "concurrent callers share one fetch")
}
