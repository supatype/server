package trustedtoken

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/conf"
)

// fixedEntry is secretEntry with two literal claims the configuration writes on every exchange.
func fixedEntry() conf.TrustedTokenIssuer {
	e := secretEntry()
	e.FixedClaims = map[string]string{"app_metadata.role": "member", "app_metadata.plan": "pro"}
	return e
}

func TestVerifyWritesFixedClaimsToAppMetadata(t *testing.T) {
	res, err := verify(t, conf.TrustedTokenIssuers{fixedEntry()}, signHS256(t, goodClaims()))
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"tenant": "acme.example.com", "account": "acme.example.com",
		"role": "member", "plan": "pro",
	}, res.AppMetadata)
	require.Equal(t, map[string]any{"nick": "ann"}, res.UserMetadata, "fixed claims never reach user_metadata")
}

func TestFixedClaimsIgnoreWhatTheTokenCarries(t *testing.T) {
	claims := goodClaims()
	claims["role"] = "admin"
	claims["plan"] = "enterprise"
	res, err := verify(t, conf.TrustedTokenIssuers{fixedEntry()}, signHS256(t, claims))
	require.NoError(t, err)
	require.Equal(t, "member", res.AppMetadata["role"], "the configuration writes the role, not the token")
	require.Equal(t, "pro", res.AppMetadata["plan"])
}

func TestFixedClaimsNeedNoTokenFields(t *testing.T) {
	e := secretEntry()
	e.Tenant, e.TenantPattern = "", ""
	e.Subject = []string{"sub"}
	e.Claims = nil
	e.FixedClaims = map[string]string{"app_metadata.role": "member"}
	res, err := verify(t, conf.TrustedTokenIssuers{e}, signHS256(t, goodClaims()))
	require.NoError(t, err)
	require.Equal(t, map[string]any{"role": "member"}, res.AppMetadata)
}

func TestFixedClaimsAreCompiledOnceWhenTheVerifierIsBuilt(t *testing.T) {
	v := newVerifier(conf.TrustedTokenIssuers{fixedEntry()})
	require.Len(t, v.entries, 1)
	require.ElementsMatch(t, []fixedClaim{{key: "role", value: "member"}, {key: "plan", value: "pro"}}, v.entries[0].fixedClaims)
}
