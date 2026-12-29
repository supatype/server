// Package authheader reads an Authorization header the way PostgREST does, so the
// gateway and the database agree on which token a request presents.
package authheader

import "strings"

// Bearer returns the token of a bearer Authorization header. The scheme matches
// in any case and is separated from the token by any run of whitespace. It
// answers "" for any other scheme and for a header with no token.
func Bearer(header string) string {
	header = strings.TrimSpace(header)
	end := 0
	for end < len(header) && !isSpace(header[end]) {
		end++
	}
	if !strings.EqualFold(header[:end], "bearer") {
		return ""
	}
	for end < len(header) && isSpace(header[end]) {
		end++
	}
	return header[end:]
}

// isSpace works on bytes because PostgREST does: 0xA0 counts on its own, even
// though it is not valid UTF-8.
func isSpace(b byte) bool {
	return b == ' ' || (b >= '\t' && b <= '\r') || b == 0xA0
}
