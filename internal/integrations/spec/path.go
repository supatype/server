package spec

import (
	"net/url"
	"strconv"
	"strings"
)

// Get reads a value from decoded JSON (maps, slices, strings, numbers) by dotted path. A numeric
// segment indexes an array. A path may end in a filter, "|host", "|lower", "|tail" or "|csv", applied
// to a string result. "|csv" splits a comma-separated string into a JSON array of trimmed non-empty
// strings. An empty path returns v itself. The second result is false when the path leads nowhere.
func Get(v any, path string) (any, bool) {
	path, filter, _ := strings.Cut(path, "|")
	cur := v
	if path != "" {
		for _, seg := range strings.Split(path, ".") {
			next, ok := step(cur, seg)
			if !ok {
				return nil, false
			}
			cur = next
		}
	}
	if filter == "" {
		return cur, true
	}
	return applyFilter(cur, filter)
}

func step(cur any, seg string) (any, bool) {
	switch node := cur.(type) {
	case map[string]any:
		val, ok := node[seg]
		return val, ok
	case []any:
		i, err := strconv.Atoi(seg)
		if err != nil || i < 0 || i >= len(node) {
			return nil, false
		}
		return node[i], true
	}
	return nil, false
}

func applyFilter(cur any, filter string) (any, bool) {
	s, ok := cur.(string)
	if !ok {
		return nil, false
	}
	switch filter {
	case "lower":
		return strings.ToLower(s), true
	case "host":
		return hostOf(s)
	case "tail":
		return tailOf(s)
	case "csv":
		if strings.TrimSpace(s) == "" {
			return []any{}, true
		}
		parts := strings.Split(s, ",")
		out := make([]any, 0, len(parts))
		for _, part := range parts {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out, true
	}
	return nil, false
}

// tailOf is the part of s after its last "/", which is the id at the end of a global id such as
// "gid://acme/Account/1234". A string with no "/" is returned as it is. A tail that is empty (the
// string ends in "/", or is empty) is no value, so a lookup that cannot name anything finds nothing.
func tailOf(s string) (any, bool) {
	tail := s[strings.LastIndex(s, "/")+1:]
	if tail == "" {
		return nil, false
	}
	return tail, true
}

// hostOf is the host of a URL, or the string itself when it is a bare host.
func hostOf(s string) (any, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	if !strings.Contains(s, "://") {
		s = "//" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, false
	}
	return u.Host, true
}
