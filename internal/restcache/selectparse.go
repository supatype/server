package restcache

import (
	"net/url"
	"sort"
	"strings"
)

// maxEmbedDepth bounds how deep a select= is followed. PostgREST has no limit of its own, and a
// request that nests hundreds of levels is not one worth caching.
const maxEmbedDepth = 8

// aggregates are the PostgREST aggregate functions, written `column.sum()` or `count()`. They look
// like an embed and read no other table.
var aggregates = map[string]bool{"sum": true, "avg": true, "max": true, "min": true, "count": true}

// EmbeddedTables returns the tables a request reads through select= embedding, sorted and without
// repeats. A select is read as PostgREST reads it: `name(...)` embeds a table, `alias:name(...)` embeds
// it under another name, `name!hint(...)` and `name!inner(...)` pick the relationship and the join, and
// `...name(...)` spreads it. Embeds nest.
//
// ok is false for anything this cannot read with certainty: a quoted name, unbalanced brackets, an
// empty item, a name with anything but letters, digits and underscores. Such a request must not be
// cached, because a table missed here is a table whose writes would never clear the answer.
func EmbeddedTables(rawQuery string) (tables []string, ok bool) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, false
	}
	set := map[string]bool{}
	for _, list := range values["select"] {
		if !collectEmbeds(list, 0, set) {
			return nil, false
		}
	}
	tables = make([]string, 0, len(set))
	for t := range set {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	return tables, true
}

// collectEmbeds reads one select list into set.
func collectEmbeds(list string, depth int, set map[string]bool) bool {
	if depth > maxEmbedDepth {
		return false
	}
	if strings.TrimSpace(list) == "" {
		return true
	}
	items, ok := splitTopLevel(list)
	if !ok {
		return false
	}
	for _, item := range items {
		if !collectItem(strings.TrimSpace(item), depth, set) {
			return false
		}
	}
	return true
}

// splitTopLevel splits on the commas that are not inside brackets. Quotes are refused rather than
// followed: PostgREST allows quoted names, and a comma or bracket inside one would be misread here.
func splitTopLevel(list string) ([]string, bool) {
	var items []string
	depth, start := 0, 0
	for i := 0; i < len(list); i++ {
		switch list[i] {
		case '"':
			return nil, false
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return nil, false
			}
		case ',':
			if depth == 0 {
				items = append(items, list[start:i])
				start = i + 1
			}
		}
	}
	if depth != 0 {
		return nil, false
	}
	return append(items, list[start:]), true
}

// collectItem reads one item of a select list: a column, an aggregate, or an embed.
func collectItem(item string, depth int, set map[string]bool) bool {
	if item == "" {
		return false
	}
	open := strings.IndexByte(item, '(')
	if open < 0 {
		return !strings.ContainsAny(item, ")")
	}
	closeAt := matchingClose(item, open)
	if closeAt < 0 {
		return false
	}
	head, inner, tail := item[:open], item[open+1:closeAt], item[closeAt+1:]
	head = stripAlias(head)
	if inner == "" && isAggregate(head) {
		return tail == "" || strings.HasPrefix(tail, "::")
	}
	if tail != "" {
		return false
	}
	name, ok := embedName(head)
	if !ok {
		return false
	}
	set[name] = true
	return collectEmbeds(inner, depth+1, set)
}

// matchingClose is the index of the bracket that closes the one at open, or -1.
func matchingClose(s string, open int) int {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// stripAlias removes `alias:` from the front of a name. A `::` is a cast, not an alias.
func stripAlias(head string) string {
	for i := 0; i < len(head); i++ {
		if head[i] != ':' {
			continue
		}
		if i+1 < len(head) && head[i+1] == ':' {
			return head
		}
		return head[i+1:]
	}
	return head
}

// isAggregate reports whether head is `count` or ends in `.sum`, `.avg` and the like.
func isAggregate(head string) bool {
	if head == "count" {
		return true
	}
	dot := strings.LastIndexByte(head, '.')
	return dot > 0 && aggregates[head[dot+1:]]
}

// embedName is the table a head embeds: it drops a `...` spread and any `!hint` or `!inner`, and
// accepts only a plain identifier.
func embedName(head string) (string, bool) {
	head = strings.TrimPrefix(strings.TrimSpace(head), "...")
	parts := strings.Split(head, "!")
	for _, p := range parts {
		if !plainIdent(p) {
			return "", false
		}
	}
	return parts[0], true
}

func plainIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		letter := c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !letter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}
