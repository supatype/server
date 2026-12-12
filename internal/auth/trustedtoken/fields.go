package trustedtoken

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/supatype/server/internal/conf"
)

const (
	maxScalarBytes = 1024
	subjectJoiner  = "|"
	// numberTag starts the identity-key form of a number. It is a control character, which no
	// string value may hold, so the number 123 and the string "123" never give the same key.
	numberTag = "\x1d"
)

// lookup finds a token field by dotted path, walking nested objects one part at a time. A
// top-level claim whose own name contains dots is never matched by its whole name, so a path
// means one thing only.
func lookup(claims map[string]any, path string) (any, bool) {
	var cur any = claims
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// plainText reports whether s is a non-empty string of sane size with no control characters.
func plainText(s string) bool {
	return s != "" && len(s) <= maxScalarBytes && !hasControl(s)
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// exactInt reads a number written as a plain integer within int64 and returns its canonical text.
// An exponent, a fraction or a value outside int64 is refused.
func exactInt(n json.Number) (string, bool) {
	s := n.String()
	if len(s) > maxScalarBytes {
		return "", false
	}
	i, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return "", false
	}
	return strconv.FormatInt(i, 10), true
}

// identityKey returns the form of a field's value that goes into an identity key. Only a string or
// an integer identifies someone. A number carries a tag, so it never equals the same text as a
// string, and a boolean never identifies anyone.
func identityKey(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		return t, plainText(t) && !strings.Contains(t, subjectJoiner)
	case json.Number:
		s, ok := exactInt(t)
		return numberTag + s, ok
	}
	return "", false
}

// mappedValue returns a mapped claim's value when it is a plain string, a boolean or a number that
// fits int64 or a finite float64. A number keeps its exact digits.
func mappedValue(v any) (any, bool) {
	switch t := v.(type) {
	case string:
		return t, plainText(t)
	case json.Number:
		return t, numberFits(t)
	case bool:
		return t, true
	}
	return nil, false
}

func numberFits(n json.Number) bool {
	s := n.String()
	if s == "" || len(s) > maxScalarBytes {
		return false
	}
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return true
	}
	f, err := strconv.ParseFloat(s, 64)
	return err == nil && !math.IsInf(f, 0) && !math.IsNaN(f)
}

// copyClaims fills the metadata the entry maps from the token. A mapped field the token lacks, or
// holds as anything but a plain value, refuses the token: the entry said these fields are part of
// the session, so a session without them is not what the project configured.
func copyClaims(e *conf.TrustedTokenIssuer, claims map[string]any, res *Result) error {
	for target, source := range e.Claims {
		v, found := lookup(claims, source)
		val, ok := mappedValue(v)
		if !found || !ok {
			return &Refusal{Reason: ReasonClaim, Integration: e.Name}
		}
		area, key, _ := strings.Cut(target, ".")
		if area == "app_metadata" {
			res.AppMetadata[key] = val
		} else {
			res.UserMetadata[key] = val
		}
	}
	return nil
}

// subjectKeys resolves the entry's subject fields in order. The tenant field is skipped, because
// the tenant leads the identity key on its own, but it is still required to be present.
func subjectKeys(e *conf.TrustedTokenIssuer, claims map[string]any) ([]string, bool) {
	parts := make([]string, 0, len(e.Subject))
	for _, p := range e.Subject {
		v, ok := lookup(claims, p)
		if !ok {
			return nil, false
		}
		k, ok := identityKey(v)
		if !ok {
			return nil, false
		}
		if e.Tenant != "" && p == e.Tenant {
			continue
		}
		parts = append(parts, k)
	}
	return parts, true
}

// joinIdentity joins the parts of an identity key in order. A part that holds the joiner never
// reaches here, because two different people could otherwise produce the same joined text.
func joinIdentity(tenant string, subject []string) string {
	if tenant != "" {
		subject = append([]string{tenant}, subject...)
	}
	return strings.Join(subject, subjectJoiner)
}
