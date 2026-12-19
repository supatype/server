package restcache

import (
	"net/url"
	"strings"

	"github.com/supatype/server/internal/tablefeed"
)

// reservedParams are query parameters that are not column filters.
var reservedParams = map[string]bool{
	"select": true, "order": true, "limit": true, "offset": true,
	"on_conflict": true, "columns": true, "apikey": true,
}

// logicalParams group filters: `or=(a.eq.1,b.eq.2)`.
var logicalParams = map[string]bool{"and": true, "or": true, "not.and": true, "not.or": true}

// filterOperators end the name part of a leaf inside a logical group.
var filterOperators = map[string]bool{
	"eq": true, "gt": true, "gte": true, "lt": true, "lte": true, "neq": true, "like": true, "ilike": true,
	"match": true, "imatch": true, "in": true, "is": true, "isdistinct": true, "fts": true, "plfts": true,
	"phfts": true, "wfts": true, "cs": true, "cd": true, "ov": true, "sl": true, "sr": true, "nxr": true,
	"nxl": true, "adj": true, "not": true,
}

// filterColumns is every column name the filters and the ordering use, resolved to the table each is read
// from. A name that cannot be placed makes the request unreadable: a name that is not a column is a
// computed field, and the caller finds that out by looking it up in the catalogue.
func filterColumns(root *node, values url.Values) ([]tablefeed.ColumnUse, bool) {
	var uses []tablefeed.ColumnUse
	add := func(u tablefeed.ColumnUse, ok bool) bool {
		if ok {
			uses = append(uses, u)
		}
		return ok
	}
	for key, vals := range values {
		switch {
		case key == "order":
			for _, v := range vals {
				if !orderColumns(root, v, add) {
					return nil, false
				}
			}
		case logicalParams[key]:
			for _, v := range vals {
				if !logicalColumns(root, v, add) {
					return nil, false
				}
			}
		case reservedParams[key]:
		default:
			if !add(resolveName(root, key)) {
				return nil, false
			}
		}
	}
	return uses, true
}

type adder func(tablefeed.ColumnUse, bool) bool

// resolveName places `col`, `embed.col` or `embed.embed.col` (each part an alias or a table name) and
// drops a json path or cast from the column.
func resolveName(root *node, name string) (tablefeed.ColumnUse, bool) {
	path := cutAt(name, "->")
	segs := strings.Split(path, ".")
	n := root
	for _, s := range segs[:len(segs)-1] {
		if n = child(n, s); n == nil {
			return tablefeed.ColumnUse{}, false
		}
	}
	col := cutAt(segs[len(segs)-1], "::")
	if !plainIdent(col) {
		return tablefeed.ColumnUse{}, false
	}
	return tablefeed.ColumnUse{Table: n.table, Name: col}, true
}

// child is the embed under n known by name, as an alias or as its table.
func child(n *node, name string) *node {
	for _, c := range n.children {
		if c.alias == name || (c.alias == "" && c.table == name) {
			return c
		}
	}
	for _, c := range n.children {
		if c.table == name {
			return c
		}
	}
	return nil
}

// orderColumns reads `name.desc,other.asc.nullsfirst,embed(name).desc`.
func orderColumns(root *node, list string, add adder) bool {
	terms, ok := splitTopLevel(list)
	if !ok {
		return false
	}
	for _, term := range terms {
		term = strings.TrimSpace(term)
		if open := strings.IndexByte(term, '('); open > 0 {
			if !add(embeddedOrderTerm(root, term, open)) {
				return false
			}
			continue
		}
		if !add(resolveName(root, strings.SplitN(term, ".", 2)[0])) {
			return false
		}
	}
	return true
}

// embeddedOrderTerm reads `embed(name)` in an order list, where open is the index of the bracket. A term
// whose bracket never closes, or that names an embed the select does not have, cannot be placed.
func embeddedOrderTerm(root *node, term string, open int) (tablefeed.ColumnUse, bool) {
	end := matchingClose(term, open)
	if end < 0 {
		return tablefeed.ColumnUse{}, false
	}
	n := child(root, term[:open])
	if n == nil {
		return tablefeed.ColumnUse{}, false
	}
	return resolveName(n, term[open+1:end])
}

// logicalColumns reads a group such as `(a.eq.1,or(b.gt.2,c.is.null))`.
func logicalColumns(root *node, group string, add adder) bool {
	group = strings.TrimSpace(group)
	if !strings.HasPrefix(group, "(") || !strings.HasSuffix(group, ")") {
		return false
	}
	items, ok := splitTopLevel(group[1 : len(group)-1])
	if !ok {
		return false
	}
	for _, item := range items {
		if !logicalLeaf(root, strings.TrimSpace(item), add) {
			return false
		}
	}
	return true
}

func logicalLeaf(root *node, item string, add adder) bool {
	for _, nested := range []string{"and", "or", "not.and", "not.or"} {
		if strings.HasPrefix(item, nested+"(") {
			return logicalColumns(root, item[len(nested):], add)
		}
	}
	segs := strings.Split(item, ".")
	for i := 1; i < len(segs); i++ {
		if filterOperators[segs[i]] {
			return add(resolveName(root, strings.Join(segs[:i], ".")))
		}
	}
	return false
}
