package trustedtoken

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/integrations/spec"
)

const (
	// maxScalarBytes is the largest plain value a claim may hold, the same limit the configuration
	// checks a fixed claim's literal against.
	maxScalarBytes = conf.MaxScalarValueBytes
	subjectJoiner  = "|"
	// numberTag starts the identity-key form of a number. It is a control character, which no
	// string value may hold, so the number 123 and the string "123" never give the same key.
	numberTag = "\x1d"
)

// lookup finds a token field by dotted path, through spec.Get, one part at a time. A
// top-level claim whose own name contains dots is never matched by its whole name, so a path
// means one thing only.
//
// The last part may end in a filter, "|host", "|lower" or "|tail", applied to a string value. An
// integration definition writes a tenant that way, for example "dest|host".
func lookup(claims map[string]any, path []string) (any, bool) {
	return spec.Get(claims, strings.Join(path, "."))
}

// plainText reports whether s is a non-empty string of sane size with no control characters.
func plainText(s string) bool {
	return s != "" && len(s) <= maxScalarBytes && strings.IndexFunc(s, unicode.IsControl) < 0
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
	if _, ok := exactInt(n); ok {
		return true
	}
	s := n.String()
	if s == "" || len(s) > maxScalarBytes {
		return false
	}
	f, err := strconv.ParseFloat(s, 64)
	return err == nil && !math.IsInf(f, 0) && !math.IsNaN(f)
}

// copyClaims fills the metadata the entry maps from the token. A mapped field the token lacks, or
// holds as anything but a plain value, refuses the token: the entry said these fields are part of
// the session, so a session without them is not what the project configured.
func copyClaims(e *entry, claims map[string]any, res *Result) error {
	for _, c := range e.claims {
		v, found := lookup(claims, c.path)
		val, ok := mappedValue(v)
		if !found || !ok {
			return &Refusal{Reason: ReasonClaim, Integration: e.Name}
		}
		if c.appMetadata {
			res.AppMetadata[c.key] = val
		} else {
			res.UserMetadata[c.key] = val
		}
	}
	return nil
}

// applyFixedClaims writes the entry's fixed claims to app_metadata. They are the configuration's
// own literals, not token input: validation keeps their destinations apart from the mapped claims
// and the keys the server owns, so they never overwrite a value the token proved.
func applyFixedClaims(e *entry, res *Result) {
	for _, c := range e.fixedClaims {
		res.AppMetadata[c.key] = c.value
	}
}

// subjectKeys resolves the entry's subject fields in order. The tenant field is skipped, because
// the tenant leads the identity key on its own, but it is still required to be present.
func subjectKeys(e *entry, claims map[string]any) ([]string, bool) {
	parts := make([]string, 0, len(e.subject))
	for _, f := range e.subject {
		v, ok := lookup(claims, f.path)
		if !ok {
			return nil, false
		}
		k, ok := identityKey(v)
		if !ok {
			return nil, false
		}
		if f.isTenant {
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
