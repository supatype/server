package trustedtoken

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/conf"
)

// maxTokenBytes caps the token read from a request. Real tokens are well under 8 KiB.
const maxTokenBytes = 16 * 1024

// Result is what a checked token proves. Every value comes from the token's verified payload and
// the entry, never from the request.
type Result struct {
	// Integration is the entry's name, the namespace of the user's identity.
	Integration string
	// Subject is the joined subject fields.
	Subject string
	// Tenant is the tenant field, empty when the entry names none.
	Tenant string
	// AppMetadata holds the claims copied from the token and the entry's fixed claims, by
	// destination key. UserMetadata holds the claims copied from the token, by destination key.
	AppMetadata  map[string]any
	UserMetadata map[string]any
	// SessionLifetime is how long the session this result opens may last from its creation.
	SessionLifetime time.Duration
}

// Verifier checks tokens against the entries it was built with. It keeps fetched key sets between
// calls, in a KeyCache that outlives it when the caller passes one in.
type Verifier struct {
	entries []*entry
	// broken is set when an entry could not be compiled. Every token is then refused, so a
	// misconfigured entry never matches loosely.
	broken error
	keys   *KeyCache
	now    func() time.Time
}

// NewVerifier compiles the entries once and builds a Verifier over them. A nil keys or now takes
// the default. If any entry does not compile the Verifier refuses every token.
func NewVerifier(entries conf.TrustedTokenIssuers, keys *KeyCache, now func() time.Time) *Verifier {
	if now == nil {
		now = time.Now
	}
	if keys == nil {
		keys = NewKeyCache(nil, now)
	}
	keys.Sync(entries)
	v := &Verifier{keys: keys, now: now}
	for _, src := range entries {
		e, err := compileEntry(src)
		if err != nil {
			logrus.WithError(err).Error("trusted token issuer cannot be used, so every token exchange is refused")
			v.broken, v.entries = err, nil
			return v
		}
		v.entries = append(v.entries, e)
	}
	return v
}

// Verify checks raw against the entries whose issuer pattern matches the token's iss, and returns
// the first entry's result that passes every check. The unverified iss only picks which entries to
// try; each candidate then checks the issuer again on the verified payload.
func (v *Verifier) Verify(ctx context.Context, raw string) (*Result, error) {
	if v.broken != nil {
		return nil, refuse(ReasonEntry, v.broken)
	}
	if raw == "" || len(raw) > maxTokenBytes {
		return nil, refuse(ReasonMalformed, errors.New("token is empty or too large"))
	}
	iss, alg, err := peek(raw)
	if err != nil {
		return nil, err
	}
	var first error
	for _, e := range v.entries {
		if !e.issuerRe.MatchString(iss) {
			continue
		}
		res, err := v.tryEntry(ctx, e, alg, raw)
		if err == nil {
			return res, nil
		}
		if first == nil {
			first = err
		}
	}
	if first == nil {
		return nil, refuse(ReasonNoIssuer, nil)
	}
	return nil, first
}

// UnverifiedIssuer is the iss a token claims, read without checking anything. It is only good for
// deciding which issuer a token was meant for, never as proof of it. A token that cannot be read
// has no issuer, so the result is empty.
func UnverifiedIssuer(raw string) string {
	iss, _, err := peek(raw)
	if err != nil {
		return ""
	}
	return iss
}

// tryEntry refuses a token whose algorithm is not the entry's before any key is looked up, so a
// token cannot make the entry fetch or use a key for an algorithm the entry did not choose.
func (v *Verifier) tryEntry(ctx context.Context, e *entry, alg, raw string) (*Result, error) {
	if alg != e.Alg {
		return nil, &Refusal{Reason: ReasonAlgorithm, Integration: e.Name}
	}
	return v.verifyWith(ctx, e, raw)
}

// peek reads the unverified issuer and algorithm. They only choose which entries to try and are
// never used as proof. A token naming an algorithm this library does not know still reports it, so
// the refusal says algorithm rather than malformed. Numbers stay as text, as in the full check, so
// a claim too large for a float reaches the check that names it instead of reading as malformed.
func peek(raw string) (iss, alg string, err error) {
	claims := jwt.MapClaims{}
	tok, _, perr := jwt.NewParser(jwt.WithJSONNumber()).ParseUnverified(raw, claims)
	if tok == nil {
		return "", "", refuse(ReasonMalformed, perr)
	}
	alg, _ = tok.Header["alg"].(string)
	if perr != nil && !errors.Is(perr, jwt.ErrTokenUnverifiable) {
		return "", "", refuse(ReasonMalformed, perr)
	}
	iss, _ = claims["iss"].(string)
	return iss, alg, nil
}

func (v *Verifier) verifyWith(ctx context.Context, e *entry, raw string) (*Result, error) {
	claims := jwt.MapClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{e.Alg}),
		jwt.WithLeeway(e.ClockSkew()),
		jwt.WithTimeFunc(v.now),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithAudience(e.Audience),
		jwt.WithJSONNumber(),
	)
	if _, err := parser.ParseWithClaims(raw, claims, v.keyFunc(ctx, e)); err != nil {
		return nil, classify(err, e.Name)
	}
	if iss, _ := claims["iss"].(string); !e.issuerRe.MatchString(iss) {
		return nil, &Refusal{Reason: ReasonIssuer, Integration: e.Name}
	}
	if err := v.checkLifetime(e, claims); err != nil {
		return nil, err
	}
	return extract(e, claims)
}

// keyFunc picks the key from the entry, never from the token. The token's algorithm is checked
// against the entry's once more here, and its jku, x5u and embedded jwk headers are not read.
func (v *Verifier) keyFunc(ctx context.Context, e *entry) jwt.Keyfunc {
	return func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != e.Alg {
			return nil, errAlgorithm
		}
		if e.UsesSecret() {
			return []byte(e.Secret), nil
		}
		kid, _ := t.Header["kid"].(string)
		return v.keys.Key(ctx, e.JWKSURL, kid, e.Alg)
	}
}

var errAlgorithm = errors.New("token algorithm is not the one the entry allows")

func (v *Verifier) checkLifetime(e *entry, claims jwt.MapClaims) error {
	exp, err := claims.GetExpirationTime()
	if err != nil || exp == nil {
		return &Refusal{Reason: ReasonMalformed, Integration: e.Name, Err: err}
	}
	if exp.Sub(v.now()) > e.MaxLifetime()+e.ClockSkew() {
		return &Refusal{Reason: ReasonLifetime, Integration: e.Name}
	}
	return nil
}

// classify turns the parser's error into a Refusal. Errors from the key lookup are reported as a
// key problem, not as a signature problem.
func classify(err error, name string) *Refusal {
	reason := ReasonSignature
	switch {
	case errors.Is(err, jwt.ErrTokenExpired):
		reason = ReasonExpired
	case errors.Is(err, jwt.ErrTokenNotValidYet), errors.Is(err, jwt.ErrTokenUsedBeforeIssued):
		reason = ReasonNotYetValid
	case errors.Is(err, jwt.ErrTokenInvalidAudience):
		reason = ReasonAudience
	case errors.Is(err, jwt.ErrTokenMalformed), errors.Is(err, jwt.ErrTokenRequiredClaimMissing):
		reason = ReasonMalformed
	case errors.Is(err, jwt.ErrTokenUnverifiable) && !errors.Is(err, jwt.ErrTokenSignatureInvalid):
		reason = ReasonKey
	}
	return &Refusal{Reason: reason, Integration: name, Err: err}
}

// extract reads the identity and the claims to copy from the verified payload.
func extract(e *entry, claims map[string]any) (*Result, error) {
	res := &Result{Integration: e.Name, SessionLifetime: e.SessionLifetime(), AppMetadata: map[string]any{}, UserMetadata: map[string]any{}}
	subject, ok := subjectKeys(e, claims)
	if !ok {
		return nil, &Refusal{Reason: ReasonSubject, Integration: e.Name}
	}
	if e.Tenant != "" {
		tenant, err := tenantOf(e, claims)
		if err != nil {
			return nil, err
		}
		res.Tenant = tenant
		res.AppMetadata["tenant"] = tenant
	}
	res.Subject = joinIdentity(res.Tenant, subject)
	if err := copyClaims(e, claims, res); err != nil {
		return nil, err
	}
	applyFixedClaims(e, res)
	return res, nil
}

func tenantOf(e *entry, claims map[string]any) (string, error) {
	v, found := lookup(claims, e.tenantPath)
	if !found {
		return "", &Refusal{Reason: ReasonTenant, Integration: e.Name}
	}
	s, ok := v.(string)
	if !ok || !plainText(s) || strings.Contains(s, subjectJoiner) || !e.tenantRe.MatchString(s) {
		return "", &Refusal{Reason: ReasonTenant, Integration: e.Name}
	}
	return s, nil
}
