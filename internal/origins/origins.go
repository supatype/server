// Package origins normalises the origins and resources the app MCP compares, so that
// "https://App.Example:443/" and "https://app.example" are one origin everywhere they are judged.
package origins

import (
	"net/url"
	"strings"
)

// Origin is the normalised origin of an absolute http or https URL: lowercase scheme and host, the
// default port dropped, no path, query or trailing slash. ok is false for anything else, including a
// URL with user information, which names no origin of its own.
func Origin(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", false
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if port == "" || (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		return scheme + "://" + host, true
	}
	return scheme + "://" + host + ":" + port, true
}

// Resource is raw with its origin normalised and any trailing slash dropped from its path. ok is
// false when raw has no origin, a query or a fragment.
func Resource(raw string) (string, bool) {
	o, ok := Origin(raw)
	if !ok {
		return "", false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return o + strings.TrimRight(u.EscapedPath(), "/"), true
}

// Set is the origins of every entry in list that has one, plus extra, as a lookup set.
func Set(list []string, extra ...string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, l := range append(append([]string{}, list...), extra...) {
		if o, ok := Origin(l); ok {
			out[o] = struct{}{}
		}
	}
	return out
}

// Has reports whether the origin of raw is in set.
func Has(set map[string]struct{}, raw string) bool {
	o, ok := Origin(raw)
	if !ok {
		return false
	}
	_, in := set[o]
	return in
}
