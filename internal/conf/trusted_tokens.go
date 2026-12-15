package conf

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// TrustedTokenIssuer is one outside token issuer a project trusts. The token_exchange grant checks
// a token from this issuer and swaps it for a session. Every field is set by the operator; nothing
// in a request can change what an entry accepts.
type TrustedTokenIssuer struct {
	// Name labels the entry. It is also the namespace of every identity the entry creates, so a
	// subject from one entry can never be the same identity as one from another entry, or from a
	// password or OAuth sign-in. It is fixed for the life of the entry's users.
	Name string `json:"name"`

	// Alg is the one signature algorithm the entry accepts. HS256, HS384 and HS512 go with Secret;
	// the RSA, ECDSA and EdDSA algorithms go with JWKSURL. A token that names any other algorithm,
	// including none, is refused.
	Alg string `json:"alg"`

	// Secret is the shared secret for an HS* algorithm.
	Secret string `json:"secret,omitempty"`

	// JWKSURL is the https address of the issuer's public keys.
	JWKSURL string `json:"jwks_url,omitempty"`

	// Issuer is the pattern the token's iss must match as a whole. A * matches one or more letters,
	// digits, hyphens or underscores and never a dot or a slash. A ** matches any run of characters
	// that are not whitespace and must be written on purpose.
	Issuer string `json:"issuer"`

	// Audience must be one of the token's aud values, exactly.
	Audience string `json:"audience"`

	// Subject lists the token fields (dotted paths) that identify the user. Their values are joined
	// in order, so a user is the same person only when every field matches.
	Subject []string `json:"subject"`

	// Tenant is the token field (dotted path) that names the tenant. Optional. When set the token
	// must carry it as a string, it leads the user's identity key (so the same subject under two
	// tenants is two users), and it is written to the user's app_metadata under "tenant".
	Tenant string `json:"tenant,omitempty"`

	// TenantPattern is required when Tenant is set. It is a RE2 expression the whole tenant value
	// must match, for example [a-z0-9-]+\.example\.com. A token whose tenant does not match is
	// refused, so a tenant can never carry text the operator did not expect.
	TenantPattern string `json:"tenant_pattern,omitempty"`

	// Claims maps a destination (app_metadata.<key> or user_metadata.<key>) to the token field
	// (dotted path) copied there on every exchange.
	Claims map[string]string `json:"claims,omitempty"`

	// FixedClaims maps an app_metadata destination (app_metadata.<key>) to a literal string written
	// there on every exchange, whatever the token carries. The values are this configuration, not
	// token input, so role and roles may be set here; provider, providers and tenant may not, and a
	// destination may not also appear in Claims.
	FixedClaims map[string]string `json:"fixed_claims,omitempty"`

	// ClockSkewSeconds is the allowance for clock differences on exp, nbf and iat. Zero means 30.
	ClockSkewSeconds int `json:"clock_skew_seconds,omitempty"`

	// MaxLifetimeSeconds refuses a token that expires further ahead than this. Zero means 600, so a
	// token that never really expires cannot be swapped for a session. At most 86400 (one day).
	MaxLifetimeSeconds int `json:"max_lifetime_seconds,omitempty"`

	// SessionLifetimeSeconds is how long a session made by this entry lasts, counted from the moment
	// it is created, however often it is refreshed. Zero means 86400 (24 hours). A shorter global
	// session time box still ends the session sooner.
	SessionLifetimeSeconds int `json:"session_lifetime_seconds,omitempty"`
}

const (
	defaultTrustedClockSkew   = 30 * time.Second
	defaultTrustedLifetime    = 600 * time.Second
	defaultTrustedSessionLife = 24 * time.Hour
	maxTrustedSessionLife     = 30 * 24 * time.Hour
	maxTrustedClockSkew       = 5 * time.Minute
	maxTrustedMaxLifetime     = 24 * time.Hour
	maxTrustedNameBytes       = 64

	// MaxScalarValueBytes is the most bytes a plain claim value may hold, whether it is copied from
	// a token or fixed by the configuration.
	MaxScalarValueBytes = 1024
)

var (
	// minSecretBytes is the shortest shared secret an HS algorithm accepts: the size of its hash. Its
	// keys are the HS algorithms.
	minSecretBytes = map[string]int{"HS256": 32, "HS384": 48, "HS512": 64}
	asymAlgs       = map[string]bool{"RS256": true, "RS384": true, "RS512": true, "PS256": true, "PS384": true, "PS512": true, "ES256": true, "ES384": true, "ES512": true, "EdDSA": true}
	nameRe         = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	targetRe       = regexp.MustCompile(`^(app_metadata|user_metadata)\.([A-Za-z][A-Za-z0-9_]{0,63})$`)
	// reservedK are app_metadata keys an outside token can never set. role and roles are read by
	// other parts of the server to grant access, so a token must not be able to write them. Fixed
	// claims are configuration rather than token input and have their own smaller list, fixedReservedK.
	reservedK = map[string]bool{"provider": true, "providers": true, "tenant": true, "role": true, "roles": true}
	// fixedReservedK are app_metadata keys a fixed claim may not set: the server owns them. role and
	// roles are not here, because a fixed claim is the project's own configuration, not token input.
	fixedReservedK = map[string]bool{"provider": true, "providers": true, "tenant": true}
)

// ClockSkew is the allowance for clock differences, with the default applied.
func (e *TrustedTokenIssuer) ClockSkew() time.Duration {
	if e.ClockSkewSeconds <= 0 {
		return defaultTrustedClockSkew
	}
	return time.Duration(e.ClockSkewSeconds) * time.Second
}

// MaxLifetime is the furthest ahead a token's exp may be, with the default applied.
func (e *TrustedTokenIssuer) MaxLifetime() time.Duration {
	if e.MaxLifetimeSeconds <= 0 {
		return defaultTrustedLifetime
	}
	return time.Duration(e.MaxLifetimeSeconds) * time.Second
}

// SessionLifetime is how long a session this entry creates lasts, with the default applied.
func (e *TrustedTokenIssuer) SessionLifetime() time.Duration {
	if e.SessionLifetimeSeconds <= 0 {
		return defaultTrustedSessionLife
	}
	return time.Duration(e.SessionLifetimeSeconds) * time.Second
}

// UsesSecret reports whether the entry checks signatures with a shared secret.
func (e *TrustedTokenIssuer) UsesSecret() bool { return isHMAC(e.Alg) }

func isHMAC(alg string) bool {
	_, ok := minSecretBytes[alg]
	return ok
}

// MarshalJSON writes the entry without its secret, so a configuration that is serialised for
// display or logging never carries it.
func (e TrustedTokenIssuer) MarshalJSON() ([]byte, error) {
	type plain TrustedTokenIssuer
	redacted := plain(e)
	if redacted.Secret != "" {
		redacted.Secret = "[redacted]"
	}
	return json.Marshal(redacted)
}

// TrustedTokenIssuers is the list of trusted outside issuers, read from
// SUPATYPE_TRUSTED_TOKEN_ISSUERS as a JSON array of entries. Unset or empty means none, and the
// token_exchange grant is then refused.
type TrustedTokenIssuers []TrustedTokenIssuer

// UnusableIssuer names an issuer an integration definition describes but that cannot be used yet,
// for example because its secret is not set. Issuer is the definition's issuer pattern, so a token
// it would have verified can be told apart from an unrelated one.
type UnusableIssuer struct {
	Name   string
	Issuer string
}

// Decode implements envconfig's Decoder. An unknown field is an error: a misspelt setting in a
// trust list must not be silently ignored.
func (t *TrustedTokenIssuers) Decode(value string) error {
	if strings.TrimSpace(value) == "" {
		*t = nil
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(value)))
	dec.DisallowUnknownFields()
	var entries []TrustedTokenIssuer
	if err := dec.Decode(&entries); err != nil {
		return fmt.Errorf("trusted token issuers must be a JSON array of entries: %w", err)
	}
	*t = entries
	return nil
}

// Validate refuses an entry that could accept a token it should not, or never accept one.
func (t *TrustedTokenIssuers) Validate() error {
	seen := map[string]bool{}
	for i := range *t {
		e := &(*t)[i]
		if err := e.validate(); err != nil {
			return fmt.Errorf("SUPATYPE_TRUSTED_TOKEN_ISSUERS entry %d (%q): %w", i, e.Name, err)
		}
		if seen[e.Name] {
			return fmt.Errorf("SUPATYPE_TRUSTED_TOKEN_ISSUERS names %q twice", e.Name)
		}
		seen[e.Name] = true
	}
	return nil
}

func (e *TrustedTokenIssuer) validate() error {
	if len(e.Name) > maxTrustedNameBytes || !nameRe.MatchString(e.Name) {
		return errors.New("name must be lowercase letters, digits, hyphens and underscores")
	}
	if err := e.validateVerify(); err != nil {
		return err
	}
	if _, err := CompileIssuerPattern(e.Issuer); err != nil {
		return err
	}
	if e.Audience == "" {
		return errors.New("audience is required")
	}
	if err := e.validateFields(); err != nil {
		return err
	}
	return e.validateDurations()
}

// validateDurations checks each seconds setting as a plain integer before anything converts it to a
// duration, so a huge value cannot wrap around during the conversion and slip past the limit.
func (e *TrustedTokenIssuer) validateDurations() error {
	if !secondsWithin(e.ClockSkewSeconds, maxTrustedClockSkew) {
		return errors.New("clock_skew_seconds must be 0 to 300")
	}
	if !secondsWithin(e.MaxLifetimeSeconds, maxTrustedMaxLifetime) {
		return errors.New("max_lifetime_seconds must be 0 (the default) or up to 86400 (1 day)")
	}
	if !secondsWithin(e.SessionLifetimeSeconds, maxTrustedSessionLife) {
		return errors.New("session_lifetime_seconds must be 0 (the default) or up to 2592000 (30 days)")
	}
	return nil
}

// secondsWithin reports whether n is from zero up to the limit, compared as integers.
func secondsWithin(n int, limit time.Duration) bool {
	return n >= 0 && int64(n) <= int64(limit/time.Second)
}

func (e *TrustedTokenIssuer) validateVerify() error {
	switch {
	case isHMAC(e.Alg):
		if len(e.Secret) < minSecretBytes[e.Alg] || e.JWKSURL != "" {
			return fmt.Errorf("%s needs a secret of at least %d bytes and no jwks_url", e.Alg, minSecretBytes[e.Alg])
		}
	case asymAlgs[e.Alg]:
		if e.Secret != "" {
			return fmt.Errorf("%s is checked with public keys, so it takes a jwks_url and no secret", e.Alg)
		}
		return validateJWKSURL(e.JWKSURL)
	default:
		return fmt.Errorf("alg %q is not supported", e.Alg)
	}
	return nil
}

func validateJWKSURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return errors.New("jwks_url must be an https address with a host, no credentials and no fragment")
	}
	return nil
}

func (e *TrustedTokenIssuer) validateFields() error {
	if len(e.Subject) == 0 {
		return errors.New("subject needs at least one token field")
	}
	for _, p := range e.Subject {
		if err := validatePath(p); err != nil {
			return fmt.Errorf("subject: %w", err)
		}
	}
	if err := e.validateTenant(); err != nil {
		return err
	}
	return e.validateClaims()
}

func (e *TrustedTokenIssuer) validateTenant() error {
	if e.Tenant == "" {
		if e.TenantPattern != "" {
			return errors.New("tenant_pattern needs a tenant field")
		}
		return nil
	}
	if err := validatePath(e.Tenant); err != nil {
		return fmt.Errorf("tenant: %w", err)
	}
	_, err := CompileTenantPattern(e.TenantPattern)
	return err
}

func (e *TrustedTokenIssuer) validateClaims() error {
	for target, source := range e.Claims {
		m := targetRe.FindStringSubmatch(target)
		if m == nil {
			return fmt.Errorf("claims destination %q must be app_metadata.<name> or user_metadata.<name>", target)
		}
		if m[1] == "app_metadata" && reservedK[m[2]] {
			return fmt.Errorf("claims destination %q is reserved", target)
		}
		if err := validatePath(source); err != nil {
			return fmt.Errorf("claims source for %q: %w", target, err)
		}
	}
	return e.validateFixedClaims()
}

// validateFixedClaims checks the literal claims an entry writes on every exchange. Their values are
// configuration, not token input, so role and roles are allowed; the keys the server owns are not.
// A destination may not also be mapped from the token, so the two kinds never overwrite each other.
func (e *TrustedTokenIssuer) validateFixedClaims() error {
	for target, value := range e.FixedClaims {
		m := targetRe.FindStringSubmatch(target)
		if m == nil || m[1] != "app_metadata" {
			return fmt.Errorf("fixed_claims destination %q must be app_metadata.<name>", target)
		}
		if fixedReservedK[m[2]] {
			return fmt.Errorf("fixed_claims destination %q is reserved", target)
		}
		if _, mapped := e.Claims[target]; mapped {
			return fmt.Errorf("fixed_claims destination %q is already mapped by claims", target)
		}
		if err := validateFixedValue(target, value); err != nil {
			return err
		}
	}
	return nil
}

// validateFixedValue checks a fixed claim's literal as plain text, like a value copied from a
// token: non-empty, within the scalar size limit and free of control characters.
func validateFixedValue(target, value string) error {
	if value == "" {
		return fmt.Errorf("fixed_claims value for %q is empty", target)
	}
	if len(value) > MaxScalarValueBytes {
		return fmt.Errorf("fixed_claims value for %q is over %d bytes", target, MaxScalarValueBytes)
	}
	if strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return fmt.Errorf("fixed_claims value for %q holds a control character", target)
	}
	return nil
}

func validatePath(p string) error {
	if p == "" {
		return errors.New("a token field name is empty")
	}
	for _, seg := range strings.Split(p, ".") {
		if seg == "" {
			return fmt.Errorf("token field %q has an empty part", p)
		}
	}
	return nil
}

// CompileIssuerPattern turns an issuer pattern into an anchored expression. Everything but a
// wildcard is literal. A single * stays inside one dot or slash delimited part, so
// https://*.example.com/admin cannot match https://a.b.example.com/admin or
// https://evil.test/x.example.com/admin. Validate checks every entry with it, and the token checker
// compiles each entry with it once.
func CompileIssuerPattern(pattern string) (*regexp.Regexp, error) {
	if pattern == "" || strings.HasPrefix(pattern, "*") || strings.Contains(pattern, "***") {
		return nil, errors.New("issuer pattern must start with literal text and use * or ** only")
	}
	if err := checkDoubleStars(pattern); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); {
		switch {
		case strings.HasPrefix(pattern[i:], "**"):
			b.WriteString(`[^\s]+`)
			i += 2
		case pattern[i] == '*':
			b.WriteString(`[A-Za-z0-9_-]+`)
			i++
		default:
			j := i
			for j < len(pattern) && pattern[j] != '*' {
				j++
			}
			b.WriteString(regexp.QuoteMeta(pattern[i:j]))
			i = j
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// checkDoubleStars allows ** only straight after a slash that follows the host, so a ** can match
// the rest of a path but can never stretch the host: https://auth.example.com** would otherwise
// match https://auth.example.com.evil.test/x.
func checkDoubleStars(pattern string) error {
	if !strings.Contains(pattern, "**") {
		return nil
	}
	start := 0
	if i := strings.Index(pattern, "://"); i >= 0 {
		start = i + 3
	}
	hostEnd := strings.Index(pattern[start:], "/")
	if hostEnd < 0 {
		return errors.New("issuer pattern may use ** only after a / that follows the host")
	}
	hostEnd += start
	for i := 0; i+1 < len(pattern); i++ {
		if pattern[i] != '*' || pattern[i+1] != '*' {
			continue
		}
		if i-1 < hostEnd || pattern[i-1] != '/' {
			return errors.New("issuer pattern may use ** only after a / that follows the host")
		}
		i++
	}
	return nil
}

// CompileTenantPattern anchors a tenant pattern at both ends, so it must match the whole value.
func CompileTenantPattern(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, errors.New("tenant_pattern is required when tenant is set")
	}
	re, err := regexp.Compile("^(?:" + pattern + ")$")
	if err != nil {
		return nil, fmt.Errorf("tenant_pattern is not a valid expression: %w", err)
	}
	return re, nil
}
