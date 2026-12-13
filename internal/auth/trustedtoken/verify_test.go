package trustedtoken

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/conf"
)

func verify(t *testing.T, entries conf.TrustedTokenIssuers, token string) (*Result, error) {
	t.Helper()
	return newVerifier(entries).Verify(context.Background(), token)
}

func TestVerifyAcceptsAGoodToken(t *testing.T) {
	res, err := verify(t, conf.TrustedTokenIssuers{secretEntry()}, signHS256(t, goodClaims()))
	require.NoError(t, err)
	require.Equal(t, "acme", res.Integration)
	require.Equal(t, "acme.example.com|user-1", res.Subject)
	require.Equal(t, "acme.example.com", res.Tenant)
	require.Equal(t, map[string]any{"tenant": "acme.example.com", "account": "acme.example.com"}, res.AppMetadata)
	require.Equal(t, map[string]any{"nick": "ann"}, res.UserMetadata)
}

func TestVerifyTakesTheTenantAndSubjectFromTheTokenOnly(t *testing.T) {
	claims := goodClaims()
	claims["dest"] = map[string]any{"host": "other.example.com"}
	res, err := verify(t, conf.TrustedTokenIssuers{secretEntry()}, signHS256(t, claims))
	require.NoError(t, err)
	require.Equal(t, "other.example.com", res.Tenant)
	require.Equal(t, "other.example.com|user-1", res.Subject)
}

func TestVerifyKeepsLargeNumbersExact(t *testing.T) {
	claims := goodClaims()
	claims["sub"] = json.Number("9007199254740993")
	res, err := verify(t, conf.TrustedTokenIssuers{secretEntry()}, signHS256(t, claims))
	require.NoError(t, err)
	require.Equal(t, "acme.example.com|\x1d9007199254740993", res.Subject, "above 2^53 the digits stay exact")
}

func TestVerifyAcceptsTimesInsideTheClockAllowance(t *testing.T) {
	cases := map[string]func(jwt.MapClaims){
		"expired a moment ago":      func(c jwt.MapClaims) { c["exp"] = testNow.Add(-10 * time.Second).Unix() },
		"not before a moment ahead": func(c jwt.MapClaims) { c["nbf"] = testNow.Add(10 * time.Second).Unix() },
		"issued a moment ahead":     func(c jwt.MapClaims) { c["iat"] = testNow.Add(10 * time.Second).Unix() },
		"audience in a list":        func(c jwt.MapClaims) { c["aud"] = []string{"other", testAud} },
		"no nbf or iat":             func(c jwt.MapClaims) { delete(c, "nbf"); delete(c, "iat") },
	}
	for name, edit := range cases {
		claims := goodClaims()
		edit(claims)
		_, err := verify(t, conf.TrustedTokenIssuers{secretEntry()}, signHS256(t, claims))
		require.NoError(t, err, name)
	}
}

type refusalCase struct {
	name   string
	entry  func(*conf.TrustedTokenIssuer)
	claims func(jwt.MapClaims)
	want   Reason
}

func TestVerifyRefusals(t *testing.T) {
	setIss := func(iss string) func(jwt.MapClaims) { return func(c jwt.MapClaims) { c["iss"] = iss } }
	subjectOnly := func(e *conf.TrustedTokenIssuer) { e.Subject = []string{"sub"} }
	cases := []refusalCase{
		{"expired", nil, func(c jwt.MapClaims) { c["exp"] = testNow.Add(-120 * time.Second).Unix() }, ReasonExpired},
		{"not yet valid", nil, func(c jwt.MapClaims) { c["nbf"] = testNow.Add(120 * time.Second).Unix() }, ReasonNotYetValid},
		{"issued in the future", nil, func(c jwt.MapClaims) { c["iat"] = testNow.Add(120 * time.Second).Unix() }, ReasonNotYetValid},
		{"no expiry", nil, func(c jwt.MapClaims) { delete(c, "exp") }, ReasonMalformed},
		{"wrong audience", nil, func(c jwt.MapClaims) { c["aud"] = "other-client" }, ReasonAudience},
		{"audience only a prefix", nil, func(c jwt.MapClaims) { c["aud"] = testAud + "0" }, ReasonAudience},
		{"audience list without ours", nil, func(c jwt.MapClaims) { c["aud"] = []string{"a", "b"} }, ReasonAudience},
		{"no audience", nil, func(c jwt.MapClaims) { delete(c, "aud") }, ReasonMalformed},
		{"issuer with an extra label", nil, setIss("https://a.b.example.com/admin"), ReasonNoIssuer},
		{"issuer with another host", nil, setIss("https://acme.example.com.evil.test/admin"), ReasonNoIssuer},
		{"issuer in the path", nil, setIss("https://evil.test/x.example.com/admin"), ReasonNoIssuer},
		{"issuer over http", nil, setIss("http://acme.example.com/admin"), ReasonNoIssuer},
		{"issuer with a suffix", nil, setIss("https://acme.example.com/admin/x"), ReasonNoIssuer},
		{"issuer with userinfo", nil, setIss("https://evil.test@acme.example.com/admin"), ReasonNoIssuer},
		{"issuer empty label", nil, setIss("https://.example.com/admin"), ReasonNoIssuer},
		{"issuer missing", nil, func(c jwt.MapClaims) { delete(c, "iss") }, ReasonNoIssuer},
		{"subject missing", nil, func(c jwt.MapClaims) { delete(c, "sub") }, ReasonSubject},
		{"subject empty", nil, func(c jwt.MapClaims) { c["sub"] = "" }, ReasonSubject},
		{"subject is an object", nil, func(c jwt.MapClaims) { c["sub"] = map[string]any{"a": 1} }, ReasonSubject},
		{"subject holds the joiner", nil, func(c jwt.MapClaims) { c["sub"] = "a|b" }, ReasonSubject},
		{"subject holds a control character", nil, func(c jwt.MapClaims) { c["sub"] = "a\u0001b" }, ReasonSubject},
		{"a subject field is missing", nil, func(c jwt.MapClaims) { delete(c, "dest") }, ReasonSubject},
		{"tenant missing", subjectOnly, func(c jwt.MapClaims) { delete(c, "dest") }, ReasonTenant},
		{"tenant not a plain value", subjectOnly, func(c jwt.MapClaims) { c["dest"] = map[string]any{"host": []string{"x"}} }, ReasonTenant},
		{"subject is a boolean", nil, func(c jwt.MapClaims) { c["sub"] = true }, ReasonSubject},
		{"subject is a fraction", nil, func(c jwt.MapClaims) { c["sub"] = json.Number("1.5") }, ReasonSubject},
		{"subject has an exponent", nil, func(c jwt.MapClaims) { c["sub"] = json.Number("1e2") }, ReasonSubject},
		{"subject is huge", nil, func(c jwt.MapClaims) { c["sub"] = json.Number("1e400") }, ReasonSubject},
		{"subject is past int64", nil, func(c jwt.MapClaims) { c["sub"] = json.Number("12345678901234567890") }, ReasonSubject},
		{"subject has 5000 digits", nil, func(c jwt.MapClaims) { c["sub"] = json.Number(strings.Repeat("9", 5000)) }, ReasonSubject},
		{"subject is a dotted top level claim", func(e *conf.TrustedTokenIssuer) { e.Subject = []string{"urn.id"} }, func(c jwt.MapClaims) { c["urn.id"] = "x" }, ReasonSubject},
		{"tenant holds a slash", subjectOnly, func(c jwt.MapClaims) { c["dest"] = map[string]any{"host": "acme.example.com/x"} }, ReasonTenant},
		{"tenant holds a question mark", subjectOnly, func(c jwt.MapClaims) { c["dest"] = map[string]any{"host": "acme.example.com?x=1"} }, ReasonTenant},
		{"tenant holds an at sign", subjectOnly, func(c jwt.MapClaims) { c["dest"] = map[string]any{"host": "evil@acme.example.com"} }, ReasonTenant},
		{"tenant is another host", subjectOnly, func(c jwt.MapClaims) { c["dest"] = map[string]any{"host": "acme.example.com.evil.test"} }, ReasonTenant},
		{"tenant fails the pattern with a listed tenant", nil, func(c jwt.MapClaims) { c["dest"] = map[string]any{"host": "Acme.Example.com"} }, ReasonTenant},
		{"tenant is a boolean", subjectOnly, func(c jwt.MapClaims) { c["dest"] = map[string]any{"host": true} }, ReasonTenant},
		{"tenant is a number", subjectOnly, func(c jwt.MapClaims) { c["dest"] = map[string]any{"host": json.Number("7")} }, ReasonTenant},
		{"mapped claim is huge", nil, func(c jwt.MapClaims) { c["nick"] = json.Number("1e400") }, ReasonClaim},
		{"mapped claim has 5000 digits", nil, func(c jwt.MapClaims) { c["nick"] = json.Number(strings.Repeat("9", 5000)) }, ReasonClaim},
		{"mapped claim is a long string", nil, func(c jwt.MapClaims) { c["nick"] = strings.Repeat("a", 2000) }, ReasonClaim},
		{"mapped claim missing", nil, func(c jwt.MapClaims) { delete(c, "nick") }, ReasonClaim},
		{"mapped claim not a plain value", nil, func(c jwt.MapClaims) { c["nick"] = []string{"a"} }, ReasonClaim},
		{"lifetime too long", func(e *conf.TrustedTokenIssuer) { e.MaxLifetimeSeconds = 60 }, func(c jwt.MapClaims) { c["exp"] = testNow.Add(time.Hour).Unix() }, ReasonLifetime},
	}
	for _, tc := range cases {
		entry := secretEntry()
		if tc.entry != nil {
			tc.entry(&entry)
		}
		claims := goodClaims()
		if tc.claims != nil {
			tc.claims(claims)
		}
		_, err := verify(t, conf.TrustedTokenIssuers{entry}, signHS256(t, claims))
		require.Equal(t, tc.want, reasonOf(t, err), tc.name)
	}
}

func TestVerifyCapsTheLifetimeAt600SecondsByDefault(t *testing.T) {
	entry := secretEntry()
	require.Zero(t, entry.MaxLifetimeSeconds)
	require.Equal(t, 600*time.Second, entry.MaxLifetime())

	inside := goodClaims()
	inside["exp"] = testNow.Add(600 * time.Second).Unix()
	_, err := verify(t, conf.TrustedTokenIssuers{entry}, signHS256(t, inside))
	require.NoError(t, err)

	long := goodClaims()
	long["exp"] = testNow.Add(24 * time.Hour).Unix()
	_, err = verify(t, conf.TrustedTokenIssuers{entry}, signHS256(t, long))
	require.Equal(t, ReasonLifetime, reasonOf(t, err))

	entry.MaxLifetimeSeconds = 3600
	_, err = verify(t, conf.TrustedTokenIssuers{entry}, signHS256(t, long))
	require.Equal(t, ReasonLifetime, reasonOf(t, err), "24 hours is still over a 1 hour cap")
	long["exp"] = testNow.Add(50 * time.Minute).Unix()
	_, err = verify(t, conf.TrustedTokenIssuers{entry}, signHS256(t, long))
	require.NoError(t, err, "an operator can raise the cap")
}

func TestVerifyAcceptsALifetimeInsideTheCap(t *testing.T) {
	entry := secretEntry()
	entry.MaxLifetimeSeconds = 60
	_, err := verify(t, conf.TrustedTokenIssuers{entry}, signHS256(t, goodClaims()))
	require.NoError(t, err)
}

func TestVerifyRefusesABadSignature(t *testing.T) {
	other := signWith(t, jwt.SigningMethodHS256, []byte("another-secret-another-secret-0000"), goodClaims(), nil)
	_, err := verify(t, conf.TrustedTokenIssuers{secretEntry()}, other)
	require.Equal(t, ReasonSignature, reasonOf(t, err))

	good := signHS256(t, goodClaims())
	parts := strings.Split(good, ".")
	forged := parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString([]byte("not the signature"))
	_, err = verify(t, conf.TrustedTokenIssuers{secretEntry()}, forged)
	require.Equal(t, ReasonSignature, reasonOf(t, err))
}

func TestVerifyRefusesTamperedClaims(t *testing.T) {
	good := signHS256(t, goodClaims())
	parts := strings.Split(good, ".")
	claims := goodClaims()
	claims["sub"] = "someone-else"
	body, err := json.Marshal(claims)
	require.NoError(t, err)
	forged := parts[0] + "." + base64.RawURLEncoding.EncodeToString(body) + "." + parts[2]
	_, err = verify(t, conf.TrustedTokenIssuers{secretEntry()}, forged)
	require.Equal(t, ReasonSignature, reasonOf(t, err))
}

func rawToken(t *testing.T, header map[string]any, claims jwt.MapClaims, signature string) string {
	t.Helper()
	h, err := json.Marshal(header)
	require.NoError(t, err)
	c, err := json.Marshal(claims)
	require.NoError(t, err)
	enc := base64.RawURLEncoding
	return enc.EncodeToString(h) + "." + enc.EncodeToString(c) + "." + signature
}

func TestVerifyRefusesAnyAlgorithmTheEntryDoesNotName(t *testing.T) {
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, goodClaims()).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	rsa := rsaKey(t)
	cases := map[string]string{
		"none":                  unsigned,
		"none with a signature": rawToken(t, map[string]any{"alg": "none"}, goodClaims(), "c2ln"),
		"none in capitals":      rawToken(t, map[string]any{"alg": "NONE"}, goodClaims(), ""),
		"other hmac size":       signWith(t, jwt.SigningMethodHS512, []byte(testSecret), goodClaims(), nil),
		"asymmetric":            signWith(t, jwt.SigningMethodRS256, rsa, goodClaims(), nil),
		"unknown algorithm":     rawToken(t, map[string]any{"alg": "HS999"}, goodClaims(), "c2ln"),
		"no algorithm":          rawToken(t, map[string]any{"typ": "JWT"}, goodClaims(), "c2ln"),
		"algorithm not text":    rawToken(t, map[string]any{"alg": 256}, goodClaims(), "c2ln"),
	}
	for name, tok := range cases {
		_, err := verify(t, conf.TrustedTokenIssuers{secretEntry()}, tok)
		require.Equal(t, ReasonAlgorithm, reasonOf(t, err), name)
	}
}

// An attacker who knows the public key signs a token with it as an HMAC secret and says HS256. An
// entry that names RS256 must refuse that without ever using the key as a secret.
func TestVerifyRefusesAlgorithmConfusion(t *testing.T) {
	priv := rsaKey(t)
	keys := &fakeKeys{body: keySetBody(t, publicJWK(t, &priv.PublicKey, "k1", "RS256"))}
	v := verifierWith(keys, &testClock{testNow}, jwksEntry("RS256"))

	forged := signWith(t, jwt.SigningMethodHS256, keys.body, goodClaims(), map[string]any{"kid": "k1"})
	_, err := v.Verify(context.Background(), forged)
	require.Equal(t, ReasonAlgorithm, reasonOf(t, err))
	require.Zero(t, keys.calls, "a token with the wrong algorithm must not cause a key fetch")
}

func TestVerifyIgnoresKeyAddressesAndKeysNamedByTheToken(t *testing.T) {
	headers := map[string]any{
		"jku": "https://evil.example.net/jwks.json",
		"x5u": "https://evil.example.net/cert.pem",
		"jwk": map[string]any{"kty": "oct", "k": base64.RawURLEncoding.EncodeToString([]byte("attacker"))},
		"kid": "attacker-key",
	}
	forged := signWith(t, jwt.SigningMethodHS256, []byte("attacker"), goodClaims(), headers)
	_, err := verify(t, conf.TrustedTokenIssuers{secretEntry()}, forged)
	require.Equal(t, ReasonSignature, reasonOf(t, err))

	priv := rsaKey(t)
	keys := &fakeKeys{body: keySetBody(t, publicJWK(t, &priv.PublicKey, "k1", "RS256"))}
	v := verifierWith(keys, &testClock{testNow}, jwksEntry("RS256"))
	headers = map[string]any{"jku": "https://evil.example.net/jwks.json", "kid": "k1"}
	ok := signWith(t, jwt.SigningMethodRS256, priv, goodClaims(), headers)
	_, err = v.Verify(context.Background(), ok)
	require.NoError(t, err)
	require.Equal(t, []string{"https://keys.example.com/jwks.json"}, keys.urls, "only the configured address is fetched")
}

func TestVerifyRefusesMalformedTokens(t *testing.T) {
	cases := map[string]string{
		"empty":           "",
		"not a token":     "abc",
		"two parts":       "a.b",
		"four parts":      "a.b.c.d",
		"bad header":      "!!!.e30.sig",
		"header not json": base64.RawURLEncoding.EncodeToString([]byte("x")) + ".e30.sig",
		"oversized":       strings.Repeat("a", maxTokenBytes+1),
	}
	for name, tok := range cases {
		_, err := verify(t, conf.TrustedTokenIssuers{secretEntry()}, tok)
		require.Equal(t, ReasonMalformed, reasonOf(t, err), name)
	}
}

func TestVerifyRefusesWhenNothingIsTrusted(t *testing.T) {
	_, err := verify(t, nil, signHS256(t, goodClaims()))
	require.Equal(t, ReasonNoIssuer, reasonOf(t, err))
}

func TestVerifyTriesEveryMatchingEntryAndNamesTheOneThatPassed(t *testing.T) {
	wrong := secretEntry()
	wrong.Name = "first"
	wrong.Secret = "a-different-secret-a-different-0000"
	right := secretEntry()
	right.Name = "second"
	elsewhere := secretEntry()
	elsewhere.Name = "elsewhere"
	elsewhere.Issuer = "https://*.example.org/admin"

	res, err := verify(t, conf.TrustedTokenIssuers{elsewhere, wrong, right}, signHS256(t, goodClaims()))
	require.NoError(t, err)
	require.Equal(t, "second", res.Integration)

	_, err = verify(t, conf.TrustedTokenIssuers{elsewhere}, signHS256(t, goodClaims()))
	require.Equal(t, ReasonNoIssuer, reasonOf(t, err), "an entry whose issuer does not match is never tried")
}

func TestVerifyDoesNotLetOneEntrySignForAnother(t *testing.T) {
	a := secretEntry()
	a.Name = "a"
	a.Audience = "client-a"
	b := secretEntry()
	b.Name = "b"
	b.Audience = "client-b"
	b.Secret = "b-secret-b-secret-b-secret-b-secret"

	claims := goodClaims()
	claims["aud"] = "client-a"
	tokenForA := signHS256(t, claims)
	res, err := verify(t, conf.TrustedTokenIssuers{b, a}, tokenForA)
	require.NoError(t, err)
	require.Equal(t, "a", res.Integration)

	_, err = verify(t, conf.TrustedTokenIssuers{b}, tokenForA)
	require.Error(t, err)
}

func subjectOf(t *testing.T, entry conf.TrustedTokenIssuer, edit func(jwt.MapClaims)) string {
	t.Helper()
	claims := goodClaims()
	edit(claims)
	res, err := verify(t, conf.TrustedTokenIssuers{entry}, signHS256(t, claims))
	require.NoError(t, err)
	return res.Subject
}

func TestVerifyKeepsANumberDistinctFromTheSameText(t *testing.T) {
	entry := secretEntry()
	entry.Subject = []string{"sub"}
	asNumber := subjectOf(t, entry, func(c jwt.MapClaims) { c["sub"] = json.Number("123") })
	asString := subjectOf(t, entry, func(c jwt.MapClaims) { c["sub"] = "123" })
	require.NotEqual(t, asNumber, asString)
	require.Equal(t, "acme.example.com|123", asString)
	require.Equal(t, "acme.example.com|\x1d123", asNumber)

	negative := subjectOf(t, entry, func(c jwt.MapClaims) { c["sub"] = json.Number("-7") })
	require.Equal(t, "acme.example.com|\x1d-7", negative)
	zero := subjectOf(t, entry, func(c jwt.MapClaims) { c["sub"] = json.Number("-0") })
	require.Equal(t, subjectOf(t, entry, func(c jwt.MapClaims) { c["sub"] = json.Number("0") }), zero)
}

func TestVerifyPutsTheTenantFirstWhetherOrNotItIsListed(t *testing.T) {
	notListed := secretEntry()
	notListed.Subject = []string{"sub"}
	other := func(c jwt.MapClaims) { c["dest"] = map[string]any{"host": "beta.example.com"} }
	same := func(jwt.MapClaims) {}

	a := subjectOf(t, notListed, same)
	b := subjectOf(t, notListed, other)
	require.Equal(t, "acme.example.com|user-1", a)
	require.Equal(t, "beta.example.com|user-1", b)
	require.NotEqual(t, a, b, "the same subject under two tenants is two identities")

	listedLast := secretEntry()
	listedLast.Subject = []string{"sub", "dest.host"}
	require.Equal(t, a, subjectOf(t, listedLast, same), "a listed tenant is not doubled and still leads")

	listedFirst := secretEntry()
	require.Equal(t, a, subjectOf(t, listedFirst, same))
}

func TestVerifyAcceptsAMappedNumberThatFits(t *testing.T) {
	entry := secretEntry()
	for _, n := range []string{"42", "-3", "1.5", "2.5e10", "9223372036854775807"} {
		claims := goodClaims()
		claims["nick"] = json.Number(n)
		res, err := verify(t, conf.TrustedTokenIssuers{entry}, signHS256(t, claims))
		require.NoError(t, err, n)
		require.Equal(t, json.Number(n), res.UserMetadata["nick"], n)
	}
}

func TestVerifyReadsADottedPathByNestingOnly(t *testing.T) {
	entry := secretEntry()
	entry.Subject = []string{"urn.id"}
	entry.Tenant, entry.TenantPattern = "", ""
	claims := goodClaims()
	claims["urn"] = map[string]any{"id": "nested"}
	claims["urn.id"] = "literal"
	res, err := verify(t, conf.TrustedTokenIssuers{entry}, signHS256(t, claims))
	require.NoError(t, err)
	require.Equal(t, "nested", res.Subject, "a top-level claim named with a dot is never read")
}

func TestVerifierRefusesEveryTokenWhenAnEntryDoesNotCompile(t *testing.T) {
	badIssuer := secretEntry()
	badIssuer.Name = "bad-issuer"
	badIssuer.Issuer = "*.example.com"
	badTenant := secretEntry()
	badTenant.Name = "bad-tenant"
	badTenant.TenantPattern = "(a"

	for name, bad := range map[string]conf.TrustedTokenIssuer{"issuer pattern": badIssuer, "tenant pattern": badTenant} {
		_, err := verify(t, conf.TrustedTokenIssuers{secretEntry(), bad}, signHS256(t, goodClaims()))
		require.Equal(t, ReasonEntry, reasonOf(t, err), name+": a good entry beside it does not make it safe")
	}
}

func TestEntriesAreCompiledOnceWhenTheVerifierIsBuilt(t *testing.T) {
	v := newVerifier(conf.TrustedTokenIssuers{secretEntry()})
	require.Len(t, v.entries, 1)
	compiled := v.entries[0]
	issuerRe, tenantRe := compiled.issuerRe, compiled.tenantRe
	require.NotNil(t, issuerRe)
	require.NotNil(t, tenantRe)
	require.Equal(t, []string{"dest", "host"}, compiled.tenantPath)
	require.Len(t, compiled.subject, 2)
	require.True(t, compiled.subject[0].isTenant)
	require.Len(t, compiled.claims, 2)

	for i := 0; i < 3; i++ {
		_, err := v.Verify(context.Background(), signHS256(t, goodClaims()))
		require.NoError(t, err)
	}
	require.Same(t, compiled, v.entries[0])
	require.Same(t, issuerRe, v.entries[0].issuerRe, "checking a token reuses the compiled pattern")
	require.Same(t, tenantRe, v.entries[0].tenantRe)
}
