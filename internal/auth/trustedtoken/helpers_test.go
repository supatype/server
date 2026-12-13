package trustedtoken

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/conf"
)

const (
	testSecret = "0123456789abcdef0123456789abcdef"
	testIssuer = "https://acme.example.com/admin"
	testAud    = "client-1"
)

var testNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func fixedNow() time.Time { return testNow }

// secretEntry is an entry that checks HS256 tokens with a shared secret.
func secretEntry() conf.TrustedTokenIssuer {
	return conf.TrustedTokenIssuer{
		Name:     "acme",
		Alg:      "HS256",
		Secret:   testSecret,
		Issuer:   "https://*.example.com/admin",
		Audience: testAud,
		Subject:  []string{"dest.host", "sub"},
		Tenant:   "dest.host",
		// TenantPattern is a host name under example.com.
		TenantPattern: `[a-z0-9-]+\.example\.com`,
		Claims:        map[string]string{"app_metadata.account": "dest.host", "user_metadata.nick": "nick"},
	}
}

// goodClaims is a payload that passes secretEntry.
func goodClaims() jwt.MapClaims {
	return jwt.MapClaims{
		"iss":  testIssuer,
		"aud":  testAud,
		"sub":  "user-1",
		"dest": map[string]any{"host": "acme.example.com"},
		"nick": "ann",
		"iat":  testNow.Add(-10 * time.Second).Unix(),
		"nbf":  testNow.Add(-10 * time.Second).Unix(),
		"exp":  testNow.Add(50 * time.Second).Unix(),
	}
}

func signWith(t *testing.T, method jwt.SigningMethod, key any, claims jwt.MapClaims, header map[string]any) string {
	t.Helper()
	tok := jwt.NewWithClaims(method, claims)
	for k, v := range header {
		tok.Header[k] = v
	}
	s, err := tok.SignedString(key)
	require.NoError(t, err)
	return s
}

func signHS256(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	return signWith(t, jwt.SigningMethodHS256, []byte(testSecret), claims, nil)
}

// newVerifier builds a Verifier over entries that never fetches a key set.
func newVerifier(entries conf.TrustedTokenIssuers) *Verifier {
	return NewVerifier(entries, NewKeyCache(func(context.Context, string) ([]byte, error) {
		return nil, errNoFetch
	}, fixedNow), fixedNow)
}

var errNoFetch = errors.New("no key set fetch expected")

// fakeKeys serves a key set body and counts the fetches. Tests that use it do not run in parallel.
type fakeKeys struct {
	body  []byte
	err   error
	calls int
	urls  []string
}

func (f *fakeKeys) fetch(_ context.Context, address string) ([]byte, error) {
	f.calls++
	f.urls = append(f.urls, address)
	if f.err != nil {
		return nil, f.err
	}
	return f.body, nil
}

func keySetBody(t *testing.T, keys ...jwk.Key) []byte {
	t.Helper()
	set := jwk.NewSet()
	for _, k := range keys {
		require.NoError(t, set.AddKey(k))
	}
	b, err := json.Marshal(set)
	require.NoError(t, err)
	return b
}

func publicJWK(t *testing.T, pub any, kid, alg string) jwk.Key {
	t.Helper()
	k, err := jwk.FromRaw(pub)
	require.NoError(t, err)
	require.NoError(t, k.Set(jwk.KeyIDKey, kid))
	if alg != "" {
		require.NoError(t, k.Set(jwk.AlgorithmKey, alg))
	}
	return k
}

func rsaKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return k
}

func ecKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(curve, rand.Reader)
	require.NoError(t, err)
	return k
}

func edKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return k
}

// jwksEntry is an entry that checks tokens with keys fetched from an address.
func jwksEntry(alg string) conf.TrustedTokenIssuer {
	e := secretEntry()
	e.Alg, e.Secret, e.JWKSURL = alg, "", "https://keys.example.com/jwks.json"
	return e
}

func reasonOf(t *testing.T, err error) Reason {
	t.Helper()
	require.Error(t, err)
	r, ok := err.(*Refusal)
	require.True(t, ok, "expected a *Refusal, got %T: %v", err, err)
	return r.Reason
}
