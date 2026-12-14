package observability

import (
	"net/url"
	"strings"
)

// redactedValue replaces the value of a query parameter that can carry a credential.
const redactedValue = "REDACTED"

// sensitiveParamWords are parts of a parameter name that mark its value as a credential: a sign-in
// token handed to an embedded app, an access or refresh token, a one-time code, a signature.
var sensitiveParamWords = []string{"token", "secret", "password", "signature", "assertion", "jwt", "apikey", "api_key"}

// sensitiveParamNames are whole parameter names that carry a credential but share no word above.
var sensitiveParamNames = map[string]bool{"code": true, "hmac": true, "sig": true, "key": true, "session": true}

// sensitiveParam reports whether a query parameter's value can carry a credential.
func sensitiveParam(name string) bool {
	name = strings.ToLower(name)
	if sensitiveParamNames[name] {
		return true
	}
	for _, word := range sensitiveParamWords {
		if strings.Contains(name, word) {
			return true
		}
	}
	return false
}

// RedactQuery returns a raw query string with the value of every credential parameter replaced by
// REDACTED. The other parameters, their order and their encoding are left as they came, so the log
// still shows what was asked for.
func RedactQuery(raw string) string {
	parts := strings.Split(raw, "&")
	for i, part := range parts {
		name, _, found := strings.Cut(part, "=")
		if !found {
			continue
		}
		decoded, err := url.QueryUnescape(name)
		if err != nil {
			decoded = name
		}
		if sensitiveParam(decoded) {
			parts[i] = name + "=" + redactedValue
		}
	}
	return strings.Join(parts, "&")
}

// RedactURL returns a URL with its query and fragment passed through RedactQuery. An implicit grant
// puts its access token in the fragment, so the fragment is treated like a query.
func RedactURL(raw string) string {
	rest, fragment, hasFragment := strings.Cut(raw, "#")
	base, query, hasQuery := strings.Cut(rest, "?")
	out := base
	if hasQuery {
		out += "?" + RedactQuery(query)
	}
	if hasFragment {
		out += "#" + RedactQuery(fragment)
	}
	return out
}
