package trustedtoken

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/conf"
)

const syncURL = "https://keys.example.com/jwks.json"

// warmCache returns a cache that has fetched syncURL once, synced to entries.
func warmCache(t *testing.T, entries conf.TrustedTokenIssuers) (*KeyCache, *fakeKeys) {
	t.Helper()
	k := rsaKey(t)
	keys := &fakeKeys{body: keySetBody(t, publicJWK(t, &k.PublicKey, "a", "RS256"))}
	cache := NewKeyCache(keys.fetch, fixedNow)
	NewVerifier(entries, cache, fixedNow)
	_, err := cache.Key(context.Background(), syncURL, "a", "RS256")
	require.NoError(t, err)
	require.Equal(t, 1, keys.calls)
	return cache, keys
}

func TestKeyCacheSurvivesAReloadWithTheSameIssuers(t *testing.T) {
	entries := conf.TrustedTokenIssuers{jwksEntry("RS256")}
	cache, keys := warmCache(t, entries)

	NewVerifier(conf.TrustedTokenIssuers{jwksEntry("RS256")}, cache, fixedNow)
	_, err := cache.Key(context.Background(), syncURL, "a", "RS256")
	require.NoError(t, err)
	require.Equal(t, 1, keys.calls, "an identical entry list keeps the cached set")
}

func TestKeyCacheIsDroppedWhenAnyIssuerSettingChanges(t *testing.T) {
	changes := map[string]func(*conf.TrustedTokenIssuer){
		"audience":   func(e *conf.TrustedTokenIssuer) { e.Audience = "other" },
		"same url":   func(e *conf.TrustedTokenIssuer) { e.ClockSkewSeconds = 5 },
		"name":       func(e *conf.TrustedTokenIssuer) { e.Name = "renamed" },
		"secret":     func(e *conf.TrustedTokenIssuer) { e.Secret = "a-secret-that-is-not-used-for-rs256" },
		"issuer":     func(e *conf.TrustedTokenIssuer) { e.Issuer = "https://*.other.test/admin" },
		"key set at": func(e *conf.TrustedTokenIssuer) { e.JWKSURL = "https://keys2.example.com/jwks.json" },
	}
	for name, change := range changes {
		cache, keys := warmCache(t, conf.TrustedTokenIssuers{jwksEntry("RS256")})
		next := jwksEntry("RS256")
		change(&next)
		NewVerifier(conf.TrustedTokenIssuers{next}, cache, fixedNow)
		_, err := cache.Key(context.Background(), syncURL, "a", "RS256")
		require.NoError(t, err, name)
		require.Equal(t, 2, keys.calls, name+": a changed list forces a refetch")
	}
}

func TestKeyCacheForgetsAddressesNoLongerConfigured(t *testing.T) {
	cache, keys := warmCache(t, conf.TrustedTokenIssuers{jwksEntry("RS256")})
	NewVerifier(nil, cache, fixedNow)
	require.Empty(t, cache.entries, "an address that left the configuration is not kept")

	NewVerifier(conf.TrustedTokenIssuers{jwksEntry("RS256")}, cache, fixedNow)
	_, err := cache.Key(context.Background(), syncURL, "a", "RS256")
	require.NoError(t, err)
	require.Equal(t, 2, keys.calls, "it is fetched fresh when it comes back")
}

func TestFingerprintNeverHoldsASecret(t *testing.T) {
	e := secretEntry()
	require.NotContains(t, fingerprint(conf.TrustedTokenIssuers{e}), testSecret)
	other := secretEntry()
	other.Secret = testSecret + "x"
	require.NotEqual(t, fingerprint(conf.TrustedTokenIssuers{e}), fingerprint(conf.TrustedTokenIssuers{other}))
}
