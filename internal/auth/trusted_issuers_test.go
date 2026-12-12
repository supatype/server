package auth

import (
	"net/http"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/conf"
)

// fakeIssuers stands in for the integrations service: the issuers its definitions describe.
type fakeIssuers struct {
	entries  conf.TrustedTokenIssuers
	unusable []conf.UnusableIssuer
}

// brokenFor is a definition that cannot be used, for the issuers that match the given pattern.
func brokenFor(name, issuer string) []conf.UnusableIssuer {
	return []conf.UnusableIssuer{{Name: name, Issuer: issuer}}
}

func (f *fakeIssuers) TrustedIssuers() (conf.TrustedTokenIssuers, []conf.UnusableIssuer) {
	return f.entries, f.unusable
}

func (ts *TokenExchangeTestSuite) issuedBy(f *fakeIssuers) {
	ts.API.issuerSource = f
	ts.T().Cleanup(func() { ts.API.issuerSource = nil })
}

func (ts *TokenExchangeTestSuite) wrongSecretEntry(name string) conf.TrustedTokenIssuer {
	e := exchangeEntry(name)
	e.Secret = "another-secret-0123456789abcdef-xyz"
	return e
}

func (ts *TokenExchangeTestSuite) TestAnIssuerFromADefinitionAloneVerifies() {
	ts.trust()
	ts.issuedBy(&fakeIssuers{entries: conf.TrustedTokenIssuers{exchangeEntry("acme")}})
	w, _ := ts.signInOnce()
	require.Equal(ts.T(), http.StatusOK, w.Code)
	require.NotEmpty(ts.T(), ts.decode(w).Token)
}

func (ts *TokenExchangeTestSuite) TestAnIssuerFromTheSettingAloneStillVerifies() {
	ts.issuedBy(&fakeIssuers{})
	w, _ := ts.signInOnce()
	require.Equal(ts.T(), http.StatusOK, w.Code)
}

func (ts *TokenExchangeTestSuite) TestNothingTrustedAnywhereMeansTheGrantIsOff() {
	ts.trust()
	ts.issuedBy(&fakeIssuers{})
	w, _ := ts.signInOnce()
	require.Equal(ts.T(), http.StatusBadRequest, w.Code)
	require.Equal(ts.T(), "unsupported_grant_type", ts.errorBody(w).Error)
}

func (ts *TokenExchangeTestSuite) TestADefinitionWinsOverTheSettingWithTheSameNameAndIsWarnedOnce() {
	hook := logtest.NewGlobal()
	ts.T().Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })
	ts.trust(ts.wrongSecretEntry("acme"))
	ts.issuedBy(&fakeIssuers{entries: conf.TrustedTokenIssuers{exchangeEntry("acme")}})

	for i := 0; i < 2; i++ {
		w, _ := ts.signInOnce()
		require.Equal(ts.T(), http.StatusOK, w.Code, "the definition's secret is the one used")
	}
	var warnings int
	for _, e := range hook.AllEntries() {
		if e.Data["integration"] == "acme" && strings.Contains(e.Message, "set by both") {
			warnings++
		}
	}
	require.Equal(ts.T(), 1, warnings, "one warning names the integration")
}

func (ts *TokenExchangeTestSuite) TestTheSettingDoesNotOverrideADefinition() {
	ts.trust(exchangeEntry("acme"))
	ts.issuedBy(&fakeIssuers{entries: conf.TrustedTokenIssuers{ts.wrongSecretEntry("acme")}})
	w, _ := ts.signInOnce()
	ts.requireRefused(w, "the definition's wrong secret is used, not the setting's")
}

func (ts *TokenExchangeTestSuite) TestADefinitionWithABadSecretRefusesWithSecretMissingAndLogsNoSecret() {
	hook := logtest.NewGlobal()
	ts.T().Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })
	ts.trust()
	ts.issuedBy(&fakeIssuers{unusable: brokenFor("acme", "https://*.example.com/admin")})
	w, tok := ts.signInOnce()

	require.Equal(ts.T(), http.StatusServiceUnavailable, w.Code)
	require.Contains(ts.T(), w.Body.String(), "secret_missing")
	require.NotContains(ts.T(), w.Body.String(), exchangeSecret)
	var named bool
	for _, e := range hook.AllEntries() {
		line, err := e.String()
		require.NoError(ts.T(), err)
		require.NotContains(ts.T(), line, exchangeSecret)
		require.NotContains(ts.T(), line, tok)
		named = named || e.Data["integrations"] == "acme"
	}
	require.True(ts.T(), named, "the log names the integration that could not be used")
}

func (ts *TokenExchangeTestSuite) TestAnUnusableDefinitionDoesNotHideAnotherIssuer() {
	ts.trust()
	ts.issuedBy(&fakeIssuers{entries: conf.TrustedTokenIssuers{exchangeEntry("acme")}, unusable: brokenFor("other", "https://*.other.test/admin")})
	w, _ := ts.signInOnce()
	require.Equal(ts.T(), http.StatusOK, w.Code)
}

func (ts *TokenExchangeTestSuite) TestAnUnusableDefinitionStillRefusesABadTokenOfAnotherIssuer() {
	ts.trust(exchangeEntry("acme"))
	ts.issuedBy(&fakeIssuers{unusable: brokenFor("other", "https://*.other.test/admin")})
	w := ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), "not-the-secret-0123456789abcdef-xxxx"))
	ts.requireRefused(w, "a bad signature is a plain refusal, not secret_missing")
}

func (ts *TokenExchangeTestSuite) TestATokenForAnUnrelatedIssuerIsRefusedPlainlyWhileADefinitionIsBroken() {
	ts.trust()
	ts.issuedBy(&fakeIssuers{unusable: brokenFor("acme", "https://*.example.com/admin")})
	claims := exchangeClaims("acme.example.com", "user-1")
	claims["iss"] = "https://unrelated.test/admin"
	w := ts.exchangeToken(ts.signed(claims, exchangeSecret))
	ts.requireRefused(w, "an issuer no definition claims is not told about a broken one")
}

func TestUnusableForMatchesOnlyTheIssuerPattern(t *testing.T) {
	broken := []conf.UnusableIssuer{
		{Name: "acme", Issuer: "https://*.example.com/admin"},
		{Name: "bad", Issuer: "*not-a-valid-pattern"},
	}
	require.Equal(t, []string{"acme"}, unusableFor(broken, "https://one.example.com/admin"))
	require.Empty(t, unusableFor(broken, "https://one.example.com.evil.test/admin"))
	require.Empty(t, unusableFor(broken, ""))
}
