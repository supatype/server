package trustedtoken

import (
	"encoding/json"
	"strings"
	"unicode"

	"github.com/supatype/server/internal/conf"
)

const (
	maxScalarBytes = 1024
	subjectJoiner  = "|"
)

// lookup finds a token field by dotted path. A claim whose own name contains dots, such as a URL,
// is found first by its whole name, then by walking the parts.
func lookup(claims map[string]any, path string) (any, bool) {
	if v, ok := claims[path]; ok {
		return v, true
	}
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

// scalar returns a field's value when it is a plain string, number or bool of sane size, and
// nothing otherwise. Numbers keep their exact digits.
func scalar(v any) (any, bool) {
	switch t := v.(type) {
	case string:
		if t == "" || len(t) > maxScalarBytes || hasControl(t) {
			return nil, false
		}
		return t, true
	case json.Number:
		return t, t.String() != ""
	case bool:
		return t, true
	}
	return nil, false
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// text is a scalar written as text, for fields that identify something.
func text(v any) (string, bool) {
	s, ok := scalar(v)
	if !ok {
		return "", false
	}
	switch t := s.(type) {
	case string:
		return t, true
	case json.Number:
		return t.String(), true
	case bool:
		if t {
			return "true", true
		}
		return "false", true
	}
	return "", false
}

// copyClaims fills the metadata the entry maps from the token. A mapped field the token lacks, or
// holds as anything but a plain value, refuses the token: the entry said these fields are part of
// the session, so a session without them is not what the project configured.
func copyClaims(e *conf.TrustedTokenIssuer, claims map[string]any, res *Result) error {
	for target, source := range e.Claims {
		v, found := lookup(claims, source)
		val, ok := scalar(v)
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

// joinSubject joins the subject fields in order. A field value that holds the joiner is refused,
// because two different people could otherwise produce the same joined text.
func joinSubject(claims map[string]any, paths []string) (string, bool) {
	parts := make([]string, 0, len(paths))
	for _, p := range paths {
		v, ok := lookup(claims, p)
		if !ok {
			return "", false
		}
		s, ok := text(v)
		if !ok || strings.Contains(s, subjectJoiner) {
			return "", false
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, subjectJoiner), true
}
