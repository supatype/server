package restcache

import (
	"net/url"
	"sort"
	"strings"

	"github.com/supatype/server/internal/tablefeed"
)

// maxEmbedDepth bounds how deep a select= is followed. PostgREST has no limit of its own, and a
// request that nests hundreds of levels is not one worth caching.
const maxEmbedDepth = 8

// aggregates are the PostgREST aggregate functions, written `column.sum()` or `count()`. They look
// like an embed and read no other table.
var aggregates = map[string]bool{"sum": true, "avg": true, "max": true, "min": true, "count": true}

// node is one level of a select: a table, the name it is embedded under, and what is read from it.
type node struct {
	table, alias string
	hints        []string
	children     []*node
	cols         []string
}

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
	root, ok := parseSelects(values, "")
	if !ok {
		return nil, false
	}
	set := map[string]bool{}
	var walk func(n *node)
	walk = func(n *node) {
		for _, c := range n.children {
			set[c.table] = true
			walk(c)
		}
	}
	walk(root)
	tables = make([]string, 0, len(set))
	for t := range set {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	return tables, true
}

// ReadOf is everything a GET reads that the request itself names: the tables it embeds, and every column
// name in its select, filters and ordering. ok is false when any of it cannot be read with certainty.
func ReadOf(table, rawQuery string) (tablefeed.Read, bool) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return tablefeed.Read{}, false
	}
	root, ok := parseSelects(values, table)
	if !ok {
		return tablefeed.Read{}, false
	}
	read := tablefeed.Read{Table: table}
	flatten(root, &read)
	uses, ok := filterColumns(root, values)
	if !ok {
		return tablefeed.Read{}, false
	}
	read.Columns = append(read.Columns, uses...)
	return read, true
}

func flatten(n *node, r *tablefeed.Read) {
	for _, c := range n.cols {
		r.Columns = append(r.Columns, tablefeed.ColumnUse{Table: n.table, Name: c})
	}
	for _, c := range n.children {
		r.Embeds = append(r.Embeds, tablefeed.Embed{Parent: n.table, Table: c.table, Hints: c.hints})
		flatten(c, r)
	}
}

func parseSelects(values url.Values, table string) (*node, bool) {
	root := &node{table: table}
	for _, list := range values["select"] {
		if !collectEmbeds(list, 0, root) {
			return nil, false
		}
	}
	return root, true
}

// collectEmbeds reads one select list into parent.
func collectEmbeds(list string, depth int, parent *node) bool {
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
		if !collectItem(strings.TrimSpace(item), depth, parent) {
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
func collectItem(item string, depth int, parent *node) bool {
	if item == "" {
		return false
	}
	open := strings.IndexByte(item, '(')
	if open < 0 {
		return !strings.ContainsAny(item, ")") && addColumn(parent, stripAlias(item))
	}
	closeAt := matchingClose(item, open)
	if closeAt < 0 {
		return false
	}
	head, inner, tail := item[:open], item[open+1:closeAt], item[closeAt+1:]
	alias, head := splitAlias(head)
	if inner == "" && isAggregate(head) {
		if tail != "" && !strings.HasPrefix(tail, "::") {
			return false
		}
		if head == "count" {
			return true
		}
		return addColumn(parent, head[:strings.LastIndexByte(head, '.')])
	}
	if tail != "" {
		return false
	}
	name, hints, ok := embedName(head)
	if !ok {
		return false
	}
	child := &node{table: name, alias: alias, hints: hints}
	parent.children = append(parent.children, child)
	return collectEmbeds(inner, depth+1, child)
}

// addColumn records a name read from a table. The cast and the json path are not part of the name.
func addColumn(n *node, raw string) bool {
	name := cutAt(cutAt(raw, "::"), "->")
	if name == "*" {
		return true
	}
	if !plainIdent(name) {
		return false
	}
	n.cols = append(n.cols, name)
	return true
}

func cutAt(s, sep string) string {
	if i := strings.Index(s, sep); i >= 0 {
		return s[:i]
	}
	return s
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

// splitAlias separates `alias:` from the front of a name. A `::` is a cast, not an alias.
func splitAlias(head string) (alias, rest string) {
	for i := 0; i < len(head); i++ {
		if head[i] != ':' {
			continue
		}
		if i+1 < len(head) && head[i+1] == ':' {
			return "", head
		}
		return strings.TrimSpace(head[:i]), head[i+1:]
	}
	return "", head
}

func stripAlias(head string) string {
	_, rest := splitAlias(head)
	return rest
}

// isAggregate reports whether head is `count` or ends in `.sum`, `.avg` and the like.
func isAggregate(head string) bool {
	if head == "count" {
		return true
	}
	dot := strings.LastIndexByte(head, '.')
	return dot > 0 && aggregates[head[dot+1:]]
}

// embedName is the table a head embeds and the hints after it: it drops a `...` spread and accepts only
// plain identifiers.
func embedName(head string) (name string, hints []string, ok bool) {
	head = strings.TrimPrefix(strings.TrimSpace(head), "...")
	parts := strings.Split(head, "!")
	for _, p := range parts {
		if !plainIdent(p) {
			return "", nil, false
		}
	}
	if len(parts) == 1 {
		return parts[0], nil, true
	}
	return parts[0], parts[1:], true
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
