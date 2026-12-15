package conf

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testSecret = "0123456789abcdef0123456789abcdef"

func validEntry() TrustedTokenIssuer {
	return TrustedTokenIssuer{
		Name:     "acme",
		Alg:      "HS256",
		Secret:   testSecret,
		Issuer:   "https://*.example.com/admin",
		Audience: "client-1",
		Subject:  []string{"dest.host", "sub"},
		Tenant:   "dest.host",
		// TenantPattern is a host name under example.com.
		TenantPattern: `[a-z0-9-]+\.example\.com`,
		Claims:        map[string]string{"app_metadata.account": "dest.host"},
	}
}

func TestTrustedTokenIssuersDecode(t *testing.T) {
	var list TrustedTokenIssuers
	require.NoError(t, list.Decode(`[{"name":"acme","alg":"HS256","secret":"`+testSecret+`","issuer":"https://*.example.com/admin","audience":"a","subject":["sub"]}]`))
	require.Len(t, list, 1)
	require.Equal(t, "acme", list[0].Name)
	require.NoError(t, list.Validate())

	var empty TrustedTokenIssuers
	require.NoError(t, empty.Decode("  "))
	require.Empty(t, empty)
}

func TestTrustedTokenIssuersDecodeRefusesBadInput(t *testing.T) {
	for name, bad := range map[string]string{
		"not json":      `acme`,
		"not an array":  `{"name":"acme"}`,
		"unknown field": `[{"name":"acme","alg":"HS256","secrt":"x"}]`,
	} {
		var list TrustedTokenIssuers
		require.Error(t, list.Decode(bad), name)
	}
}

func TestFixedClaimsAreReadFromTheEntryJSON(t *testing.T) {
	var list TrustedTokenIssuers
	require.NoError(t, list.Decode(`[{"name":"acme","alg":"HS256","secret":"`+testSecret+`","issuer":"https://*.example.com/admin","audience":"a","subject":["sub"],"fixed_claims":{"app_metadata.role":"member"}}]`))
	require.Equal(t, map[string]string{"app_metadata.role": "member"}, list[0].FixedClaims)
	require.NoError(t, list.Validate())
}

func TestFixedClaimsAreWrittenOutAsConfiguration(t *testing.T) {
	e := validEntry()
	e.FixedClaims = map[string]string{"app_metadata.role": "member"}
	out, err := json.Marshal(e)
	require.NoError(t, err)
	require.Contains(t, string(out), `"fixed_claims":{"app_metadata.role":"member"}`, "a fixed claim is configuration, not a secret")
}

func TestTrustedTokenIssuersValidate(t *testing.T) {
	jwks := func(e *TrustedTokenIssuer) {
		e.Alg, e.Secret, e.JWKSURL = "RS256", "", "https://keys.example.com/jwks.json"
	}
	cases := map[string]struct {
		edit    func(*TrustedTokenIssuer)
		wantErr string
	}{
		"valid secret entry":               {func(e *TrustedTokenIssuer) {}, ""},
		"valid jwks entry":                 {jwks, ""},
		"alg none":                         {func(e *TrustedTokenIssuer) { e.Alg = "none" }, "not supported"},
		"alg empty":                        {func(e *TrustedTokenIssuer) { e.Alg = "" }, "not supported"},
		"alg unknown":                      {func(e *TrustedTokenIssuer) { e.Alg = "HS999" }, "not supported"},
		"short secret":                     {func(e *TrustedTokenIssuer) { e.Secret = "short" }, "secret of at least"},
		"HS256 31 bytes":                   {func(e *TrustedTokenIssuer) { e.Secret = testSecret[:31] }, "at least 32"},
		"HS384 32 bytes":                   {func(e *TrustedTokenIssuer) { e.Alg = "HS384" }, "at least 48"},
		"HS384 48 bytes":                   {func(e *TrustedTokenIssuer) { e.Alg, e.Secret = "HS384", strings.Repeat("k", 48) }, ""},
		"HS512 32 bytes":                   {func(e *TrustedTokenIssuer) { e.Alg = "HS512" }, "at least 64"},
		"HS512 63 bytes":                   {func(e *TrustedTokenIssuer) { e.Alg, e.Secret = "HS512", strings.Repeat("k", 63) }, "at least 64"},
		"HS512 64 bytes":                   {func(e *TrustedTokenIssuer) { e.Alg, e.Secret = "HS512", strings.Repeat("k", 64) }, ""},
		"hmac with jwks":                   {func(e *TrustedTokenIssuer) { e.JWKSURL = "https://k.example.com/j" }, "no jwks_url"},
		"asym with secret":                 {func(e *TrustedTokenIssuer) { jwks(e); e.Secret = testSecret }, "no secret"},
		"jwks over http":                   {func(e *TrustedTokenIssuer) { jwks(e); e.JWKSURL = "http://k.example.com/j" }, "https"},
		"jwks with credentials":            {func(e *TrustedTokenIssuer) { jwks(e); e.JWKSURL = "https://u:p@k.example.com/j" }, "https"},
		"jwks no host":                     {func(e *TrustedTokenIssuer) { jwks(e); e.JWKSURL = "https:///j" }, "https"},
		"jwks missing":                     {func(e *TrustedTokenIssuer) { jwks(e); e.JWKSURL = "" }, "https"},
		"name uppercase":                   {func(e *TrustedTokenIssuer) { e.Name = "Acme" }, "name must"},
		"name empty":                       {func(e *TrustedTokenIssuer) { e.Name = "" }, "name must"},
		"name with colon":                  {func(e *TrustedTokenIssuer) { e.Name = "a:b" }, "name must"},
		"issuer empty":                     {func(e *TrustedTokenIssuer) { e.Issuer = "" }, "issuer pattern"},
		"issuer starts wildcard":           {func(e *TrustedTokenIssuer) { e.Issuer = "*.example.com" }, "issuer pattern"},
		"issuer triple star":               {func(e *TrustedTokenIssuer) { e.Issuer = "https://***.example.com" }, "issuer pattern"},
		"audience empty":                   {func(e *TrustedTokenIssuer) { e.Audience = "" }, "audience"},
		"no subject":                       {func(e *TrustedTokenIssuer) { e.Subject = nil }, "subject"},
		"subject empty path":               {func(e *TrustedTokenIssuer) { e.Subject = []string{"a..b"} }, "empty part"},
		"tenant empty part":                {func(e *TrustedTokenIssuer) { e.Tenant = "a." }, "empty part"},
		"claim bad destination":            {func(e *TrustedTokenIssuer) { e.Claims = map[string]string{"role": "sub"} }, "destination"},
		"claim nested key":                 {func(e *TrustedTokenIssuer) { e.Claims = map[string]string{"app_metadata.a.b": "sub"} }, "destination"},
		"claim reserved provider":          {func(e *TrustedTokenIssuer) { e.Claims = map[string]string{"app_metadata.provider": "sub"} }, "reserved"},
		"claim reserved tenant":            {func(e *TrustedTokenIssuer) { e.Claims = map[string]string{"app_metadata.tenant": "sub"} }, "reserved"},
		"claim reserved providers":         {func(e *TrustedTokenIssuer) { e.Claims = map[string]string{"app_metadata.providers": "sub"} }, "reserved"},
		"claim reserved role":              {func(e *TrustedTokenIssuer) { e.Claims = map[string]string{"app_metadata.role": "sub"} }, "reserved"},
		"claim reserved roles":             {func(e *TrustedTokenIssuer) { e.Claims = map[string]string{"app_metadata.roles": "sub"} }, "reserved"},
		"user_metadata role is fine":       {func(e *TrustedTokenIssuer) { e.Claims = map[string]string{"user_metadata.role": "sub"} }, ""},
		"double star on the host":          {func(e *TrustedTokenIssuer) { e.Issuer = "https://auth.example.com**" }, "after a /"},
		"double star in the host":          {func(e *TrustedTokenIssuer) { e.Issuer = "https://auth.**.com/x" }, "after a /"},
		"double star not after a slash":    {func(e *TrustedTokenIssuer) { e.Issuer = "https://auth.example.com/a**" }, "after a /"},
		"double star after the path slash": {func(e *TrustedTokenIssuer) { e.Issuer = "https://auth.example.com/**" }, ""},
		"tenant without a pattern":         {func(e *TrustedTokenIssuer) { e.TenantPattern = "" }, "tenant_pattern is required"},
		"tenant pattern is not RE2":        {func(e *TrustedTokenIssuer) { e.TenantPattern = "(a" }, "not a valid expression"},
		"tenant pattern lookahead":         {func(e *TrustedTokenIssuer) { e.TenantPattern = "(?=a)a" }, "not a valid expression"},
		"tenant pattern without tenant":    {func(e *TrustedTokenIssuer) { e.Tenant = "" }, "needs a tenant field"},
		"claim bad source":                 {func(e *TrustedTokenIssuer) { e.Claims = map[string]string{"user_metadata.x": ""} }, "empty"},
		"fixed claim role is allowed":      {func(e *TrustedTokenIssuer) { e.FixedClaims = map[string]string{"app_metadata.role": "member"} }, ""},
		"fixed claim roles is allowed":     {func(e *TrustedTokenIssuer) { e.FixedClaims = map[string]string{"app_metadata.roles": "member,editor"} }, ""},
		"fixed claim reserved provider":    {func(e *TrustedTokenIssuer) { e.FixedClaims = map[string]string{"app_metadata.provider": "acme"} }, "reserved"},
		"fixed claim reserved providers":   {func(e *TrustedTokenIssuer) { e.FixedClaims = map[string]string{"app_metadata.providers": "acme"} }, "reserved"},
		"fixed claim reserved tenant": {func(e *TrustedTokenIssuer) {
			e.FixedClaims = map[string]string{"app_metadata.tenant": "acme.example.com"}
		}, "reserved"},
		"fixed claim bad destination": {func(e *TrustedTokenIssuer) { e.FixedClaims = map[string]string{"role": "member"} }, "destination"},
		"fixed claim user_metadata":   {func(e *TrustedTokenIssuer) { e.FixedClaims = map[string]string{"user_metadata.plan": "pro"} }, "destination"},
		"fixed claim nested key":      {func(e *TrustedTokenIssuer) { e.FixedClaims = map[string]string{"app_metadata.a.b": "x"} }, "destination"},
		"fixed claim empty value":     {func(e *TrustedTokenIssuer) { e.FixedClaims = map[string]string{"app_metadata.plan": ""} }, "empty"},
		"fixed claim value too long": {func(e *TrustedTokenIssuer) {
			e.FixedClaims = map[string]string{"app_metadata.plan": strings.Repeat("a", MaxScalarValueBytes+1)}
		}, "over"},
		"fixed claim value at the limit": {func(e *TrustedTokenIssuer) {
			e.FixedClaims = map[string]string{"app_metadata.plan": strings.Repeat("a", MaxScalarValueBytes)}
		}, ""},
		"fixed claim control character":  {func(e *TrustedTokenIssuer) { e.FixedClaims = map[string]string{"app_metadata.plan": "pro\n"} }, "control character"},
		"fixed claim duplicates a claim": {func(e *TrustedTokenIssuer) { e.FixedClaims = map[string]string{"app_metadata.account": "other"} }, "already mapped"},
		"skew negative":                  {func(e *TrustedTokenIssuer) { e.ClockSkewSeconds = -1 }, "clock_skew"},
		"skew too large":                 {func(e *TrustedTokenIssuer) { e.ClockSkewSeconds = 3600 }, "clock_skew"},
		"lifetime negative":              {func(e *TrustedTokenIssuer) { e.MaxLifetimeSeconds = -5 }, "max_lifetime"},
		"session lifetime negative":      {func(e *TrustedTokenIssuer) { e.SessionLifetimeSeconds = -1 }, "session_lifetime"},
		"session lifetime over 30 days":  {func(e *TrustedTokenIssuer) { e.SessionLifetimeSeconds = 2592001 }, "session_lifetime"},
		"session lifetime at 30 days":    {func(e *TrustedTokenIssuer) { e.SessionLifetimeSeconds = 2592000 }, ""},
		"session lifetime wraps":         {func(e *TrustedTokenIssuer) { e.SessionLifetimeSeconds = 10_000_000_000 }, "session_lifetime"},
		"session lifetime max int":       {func(e *TrustedTokenIssuer) { e.SessionLifetimeSeconds = math.MaxInt }, "session_lifetime"},
		"lifetime over one day":          {func(e *TrustedTokenIssuer) { e.MaxLifetimeSeconds = 86401 }, "up to 86400 (1 day)"},
		"lifetime at one day":            {func(e *TrustedTokenIssuer) { e.MaxLifetimeSeconds = 86400 }, ""},
		"lifetime wraps":                 {func(e *TrustedTokenIssuer) { e.MaxLifetimeSeconds = 10_000_000_000 }, "max_lifetime"},
		"lifetime max int":               {func(e *TrustedTokenIssuer) { e.MaxLifetimeSeconds = math.MaxInt }, "max_lifetime"},
		"skew wraps":                     {func(e *TrustedTokenIssuer) { e.ClockSkewSeconds = 10_000_000_000 }, "clock_skew"},
		"skew max int":                   {func(e *TrustedTokenIssuer) { e.ClockSkewSeconds = math.MaxInt }, "clock_skew"},
		"skew at five minutes":           {func(e *TrustedTokenIssuer) { e.ClockSkewSeconds = 300 }, ""},
	}
	for name, tc := range cases {
		e := validEntry()
		tc.edit(&e)
		list := TrustedTokenIssuers{e}
		err := list.Validate()
		if tc.wantErr == "" {
			require.NoError(t, err, name)
			continue
		}
		require.Error(t, err, name)
		require.Contains(t, err.Error(), tc.wantErr, name)
	}
}

func TestTrustedTokenIssuersValidateRefusesDuplicateNames(t *testing.T) {
	list := TrustedTokenIssuers{validEntry(), validEntry()}
	err := list.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "twice")
}

func TestTrustedTokenIssuerMatchesIssuer(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		iss     string
		want    bool
	}{
		{"one label", "https://*.example.com/admin", "https://acme.example.com/admin", true},
		{"hyphen and digits", "https://*.example.com/admin", "https://acct-42.example.com/admin", true},
		{"wildcard does not cross a dot", "https://*.example.com/admin", "https://a.b.example.com/admin", false},
		{"wildcard does not cross a slash", "https://*.example.com/admin", "https://evil.test/x.example.com/admin", false},
		{"wildcard is not empty", "https://*.example.com/admin", "https://.example.com/admin", false},
		{"suffix appended", "https://*.example.com/admin", "https://acme.example.com/admin/extra", false},
		{"suffix host appended", "https://*.example.com/admin", "https://acme.example.com.evil.test/admin", false},
		{"prefix prepended", "https://*.example.com/admin", "xhttps://acme.example.com/admin", false},
		{"userinfo trick", "https://*.example.com/admin", "https://evil.test@acme.example.com/admin", false},
		{"wrong scheme", "https://*.example.com/admin", "http://acme.example.com/admin", false},
		{"dot is literal", "https://*.example.com/admin", "https://acme.exampleXcom/admin", false},
		{"exact match", "https://auth.example.com", "https://auth.example.com", true},
		{"exact mismatch", "https://auth.example.com", "https://auth.example.org", false},
		{"case is exact", "https://auth.example.com", "https://AUTH.example.com", false},
		{"double star crosses on purpose", "https://auth.example.com/**", "https://auth.example.com/a/b", true},
		{"double star still needs text", "https://auth.example.com/**", "https://auth.example.com/", false},
		{"double star stops at whitespace", "https://auth.example.com/**", "https://auth.example.com/a b", false},
		{"double star does not stretch the host", "https://auth.example.com/**", "https://auth.example.com.evil.test/x", false},
		{"double star after a deeper slash", "https://auth.example.com/a/**", "https://auth.example.com/a/b/c", true},
		{"empty iss", "https://auth.example.com", "", false},
	}
	for _, tc := range cases {
		re, err := CompileIssuerPattern(tc.pattern)
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, re.MatchString(tc.iss), tc.name)
	}
}

func TestTrustedTokenIssuerNeverMarshalsItsSecret(t *testing.T) {
	e := validEntry()
	out, err := json.Marshal(e)
	require.NoError(t, err)
	require.False(t, strings.Contains(string(out), testSecret), "the secret must not be written out")

	out, err = json.Marshal(TrustedTokenIssuers{e})
	require.NoError(t, err)
	require.False(t, strings.Contains(string(out), testSecret))
}

func TestTenantPatternMatchesAsAWhole(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		tenant  string
		want    bool
	}{
		{"whole value", validEntry().TenantPattern, "acme.example.com", true},
		{"not anchored at the end", validEntry().TenantPattern, "acme.example.com.evil.test", false},
		{"not anchored at the start", validEntry().TenantPattern, "x/acme.example.com", false},
		{"trailing newline", validEntry().TenantPattern, "acme.example.com\n", false},
		{"alternation first branch", "a|b", "a", true},
		{"an alternation is still anchored as a whole", "a|b", "ab", false},
	}
	for _, tc := range cases {
		re, err := CompileTenantPattern(tc.pattern)
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, re.MatchString(tc.tenant), tc.name)
	}
}

func TestTrustedTokenIssuerDefaults(t *testing.T) {
	cases := []struct {
		name      string
		get       func(*TrustedTokenIssuer) time.Duration
		set       func(*TrustedTokenIssuer)
		byDefault time.Duration
		afterSet  time.Duration
	}{
		{"max lifetime", (*TrustedTokenIssuer).MaxLifetime, func(e *TrustedTokenIssuer) { e.MaxLifetimeSeconds = 120 }, 600 * time.Second, 120 * time.Second},
		{"session lifetime", (*TrustedTokenIssuer).SessionLifetime, func(e *TrustedTokenIssuer) { e.SessionLifetimeSeconds = 7200 }, 24 * time.Hour, 2 * time.Hour},
		{"clock skew", (*TrustedTokenIssuer).ClockSkew, func(e *TrustedTokenIssuer) { e.ClockSkewSeconds = 10 }, 30 * time.Second, 10 * time.Second},
	}
	for _, tc := range cases {
		e := TrustedTokenIssuer{}
		require.Equal(t, tc.byDefault, tc.get(&e), tc.name+" default")
		tc.set(&e)
		require.Equal(t, tc.afterSet, tc.get(&e), tc.name+" set")
	}
}

func TestTrustedTokenIssuersAreReadFromTheEnvironment(t *testing.T) {
	setMinimalEnv(t)

	cfg, err := LoadGlobalFromEnv()
	require.NoError(t, err)
	require.Empty(t, cfg.TrustedTokenIssuers, "nothing is trusted by default")

	t.Setenv("SUPATYPE_TRUSTED_TOKEN_ISSUERS", `[{"name":"acme","alg":"HS256","secret":"`+testSecret+`","issuer":"https://*.example.com/admin","audience":"a","subject":["sub"]}]`)
	cfg, err = LoadGlobalFromEnv()
	require.NoError(t, err)
	require.Len(t, cfg.TrustedTokenIssuers, 1)
	require.Equal(t, "acme", cfg.TrustedTokenIssuers[0].Name)

	t.Setenv("SUPATYPE_TRUSTED_TOKEN_ISSUERS", `[{"name":"acme","alg":"none","issuer":"https://x.example.com","audience":"a","subject":["sub"]}]`)
	_, err = LoadGlobalFromEnv()
	require.Error(t, err, "an entry that could accept an unsigned token stops the server starting")
}
