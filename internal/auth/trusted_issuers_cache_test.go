package auth

import (
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/auth/trustedtoken"
	"github.com/supatype/server/internal/conf"
)

func TestIssuerCacheBuildsAgainOnlyWhenAListChanges(t *testing.T) {
	var cache issuerCache
	keys := trustedtoken.NewKeyCache(nil, nil)
	now := time.Now
	configured := conf.TrustedTokenIssuers{exchangeEntry("setting")}
	defined := conf.TrustedTokenIssuers{exchangeEntry("acme")}

	first := cache.verifier(configured, defined, keys, now)
	require.NotNil(t, first)
	require.Same(t, first, cache.verifier(configured, defined, keys, now), "unchanged lists must not rebuild")

	// A fresh copy with the same content, as the definitions' source returns on every call.
	again := conf.TrustedTokenIssuers{exchangeEntry("acme")}
	require.Same(t, first, cache.verifier(configured, again, keys, now))

	changed := exchangeEntry("acme")
	changed.Secret = "another-secret-0123456789abcdef-xyz"
	require.NotSame(t, first, cache.verifier(configured, conf.TrustedTokenIssuers{changed}, keys, now), "a changed secret must rebuild")
}

func TestWithTrustedSignInSetsAllThreeParts(t *testing.T) {
	keys := trustedtoken.NewKeyCache(nil, nil)
	obtainer, issuers := &fakeObtainer{}, &fakeIssuers{}
	a := &API{}
	WithTrustedSignIn(TrustedSignIn{Keys: keys, Obtainer: obtainer, Issuers: issuers}).apply(a)
	require.Same(t, keys, a.trustedKeys)
	require.Same(t, obtainer, a.keyObtainer)
	require.Same(t, issuers, a.issuerSource)
}

func TestMergeIssuersKeepsTheDefinitionAndWarnsOncePerBuild(t *testing.T) {
	hook := logtest.NewGlobal()
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })

	merged := mergeIssuers(
		conf.TrustedTokenIssuers{exchangeEntry("both"), exchangeEntry("setting")},
		conf.TrustedTokenIssuers{exchangeEntry("both"), exchangeEntry("acme")},
	)
	var names []string
	for _, e := range merged {
		names = append(names, e.Name)
	}
	require.Equal(t, []string{"both", "acme", "setting"}, names)
	require.Len(t, hook.AllEntries(), 1)
	require.Equal(t, "both", hook.LastEntry().Data["integration"])
}
