// Package pgrstlogic builds and checks PostgREST logic trees, the value of an `or=` or `and=` query
// parameter such as `(a.gt.1,and(a.eq.1,b.gt."x"))`.
//
// The app MCP sends a keyset page as one of these, and the gateway admits one only when every column
// is an exposed field, every operator is on the allow-list and every value is a plain literal. The
// checker is a strict parser of a small grammar: anything it does not read exactly is refused, so a
// value cannot carry syntax PostgREST would read as another column, operator or branch.
package pgrstlogic

import (
	"slices"
	"strings"
)

// Operators are the comparison operators a logic tree may use: the filter allow-list of the app MCP
// and the Studio MCP. Negation, quantifiers and full-text operators are not on it.
var Operators = []string{"eq", "neq", "gt", "gte", "lt", "lte", "like", "ilike", "is", "in", "cs", "cd"}

// Limits that keep a tree small. MaxDepth counts the parameter's own group as 1, so
// `or=(a.eq.1,and(b.eq.2))` is depth 2.
const (
	MaxDepth      = 2
	maxConditions = 64
	maxLength     = 8192

	backslash = '\\'
	dquote    = '"'
)

// Quote writes v as a double-quoted PostgREST value, escaping the backslash and the double quote.
// A quoted value may hold commas, parentheses and dots without meaning anything to the parser.
func Quote(v string) string {
	var b strings.Builder
	b.Grow(len(v) + 2)
	b.WriteByte(dquote)
	for i := 0; i < len(v); i++ {
		if v[i] == dquote || v[i] == backslash {
			b.WriteByte(backslash)
		}
		b.WriteByte(v[i])
	}
	b.WriteByte(dquote)
	return b.String()
}

// Cond is `column.op.value` with the value quoted.
func Cond(column, op, value string) string { return column + "." + op + "." + Quote(value) }

// IsNull is `column.is.null`.
func IsNull(column string) string { return column + ".is.null" }

// And is `and(a,b,...)`.
func And(items ...string) string { return "and(" + strings.Join(items, ",") + ")" }

// Group is `(a,b,...)`, the value of an `or=` parameter.
func Group(items ...string) string { return "(" + strings.Join(items, ",") + ")" }

// Check reports whether expr, the value of an `or=` or `and=` parameter, is a logic tree the app MCP
// may send: a parenthesised group of conditions and nested and(...) or or(...) groups, at most
// MaxDepth deep, each condition a column for which exposed is true, an operator from Operators and a
// literal value. When it is not, offender names the part that was refused (a column, an operator or a
// fragment), never empty.
func Check(expr string, exposed func(column string) bool) (offender string, ok bool) {
	if len(expr) > maxLength {
		return "(expression too long)", false
	}
	p := &parser{s: expr, exposed: exposed}
	if !p.group(1) || p.i != len(p.s) {
		return p.fail(), false
	}
	return "", true
}

type parser struct {
	s       string
	i       int
	exposed func(string) bool
	conds   int
	bad     string
}

// reject records the first thing refused and reports false, so callers can return it directly.
func (p *parser) reject(what string) bool {
	if p.bad == "" {
		p.bad = what
	}
	return false
}

func (p *parser) fail() string {
	if p.bad != "" {
		return p.bad
	}
	rest := p.s[min(p.i, len(p.s)):]
	if len(rest) > 24 {
		rest = rest[:24]
	}
	return "(syntax error near " + Quote(rest) + ")"
}

func (p *parser) peek() byte {
	if p.i < len(p.s) {
		return p.s[p.i]
	}
	return 0
}

func (p *parser) eat(c byte) bool {
	if p.i < len(p.s) && p.s[p.i] == c {
		p.i++
		return true
	}
	return false
}

// group reads `(item,item,...)` at the given depth.
func (p *parser) group(depth int) bool {
	if depth > MaxDepth {
		return p.reject("(nested too deep)")
	}
	if !p.eat('(') {
		return false
	}
	for {
		if !p.item(depth) {
			return false
		}
		if p.eat(',') {
			continue
		}
		return p.eat(')')
	}
}

// item reads a nested group or a condition.
func (p *parser) item(depth int) bool {
	for _, word := range []string{"and", "or"} {
		if strings.HasPrefix(p.s[p.i:], word+"(") {
			p.i += len(word)
			return p.group(depth + 1)
		}
	}
	return p.condition()
}

// condition reads `column.op.value`.
func (p *parser) condition() bool {
	if p.conds++; p.conds > maxConditions {
		return p.reject("(too many conditions)")
	}
	start := p.i
	for p.i < len(p.s) && isIdentChar(p.s[p.i], p.i == start) {
		p.i++
	}
	column := p.s[start:p.i]
	if column == "" || !p.eat('.') {
		return p.reject(p.fragment(start))
	}
	if !p.exposed(column) {
		return p.reject(column)
	}
	opStart := p.i
	for p.i < len(p.s) && p.s[p.i] >= 'a' && p.s[p.i] <= 'z' {
		p.i++
	}
	op := p.s[opStart:p.i]
	if !slices.Contains(Operators, op) || !p.eat('.') {
		return p.reject(column + "." + p.fragment(opStart))
	}
	return p.value(column, op)
}

// fragment is the text from start to the next separator, for a refusal message.
func (p *parser) fragment(start int) string {
	end := start
	for end < len(p.s) && !strings.ContainsRune(",()", rune(p.s[end])) && end-start < 40 {
		end++
	}
	if end == start {
		return "(empty)"
	}
	return p.s[start:end]
}

func (p *parser) value(column, op string) bool {
	switch op {
	case "in":
		if p.list('(', ')') {
			return true
		}
	case "cs", "cd":
		if p.list('{', '}') || p.list('(', ')') {
			return true
		}
	case "is":
		for _, word := range []string{"null", "true", "false", "unknown"} {
			if strings.HasPrefix(p.s[p.i:], word) && p.endsItem(p.i+len(word)) {
				p.i += len(word)
				return true
			}
		}
	default:
		if p.scalar() {
			return true
		}
	}
	return p.reject(column + "." + op + " value")
}

// endsItem reports whether position j ends a value: a comma or a close paren.
func (p *parser) endsItem(j int) bool {
	return j < len(p.s) && (p.s[j] == ',' || p.s[j] == ')')
}

// list reads a bracketed list of scalars. It restores the position when the list is not there, so
// a caller can try another bracket.
func (p *parser) list(open, closer byte) bool {
	save := p.i
	if !p.eat(open) {
		return false
	}
	for !p.eat(closer) {
		if !p.scalar() || !(p.eat(',') || p.peek() == closer) {
			p.i = save
			return false
		}
	}
	if !p.endsItem(p.i) {
		p.i = save
		return false
	}
	return true
}

// scalar reads a quoted string or a bare literal.
func (p *parser) scalar() bool {
	if p.peek() == dquote {
		return p.quoted()
	}
	start := p.i
	for p.i < len(p.s) && bareChar(p.s[p.i]) {
		p.i++
	}
	return p.i > start
}

// quoted reads a double-quoted string whose only escapes are \" and \\, and that is followed by a
// comma or a close of the list or group.
func (p *parser) quoted() bool {
	p.i++
	for p.i < len(p.s) {
		switch c := p.s[p.i]; {
		case c == dquote:
			p.i++
			return p.i < len(p.s) && strings.IndexByte(",)}", p.s[p.i]) >= 0
		case c == backslash:
			if p.i+1 >= len(p.s) || (p.s[p.i+1] != dquote && p.s[p.i+1] != backslash) {
				return false
			}
			p.i += 2
		case c < 0x20 || c == 0x7f:
			return false
		default:
			p.i++
		}
	}
	return false
}

// bareChar is a character a bare (unquoted) literal may hold. Everything with a meaning to the
// parser, and every control character, is left out.
func bareChar(c byte) bool {
	return c >= 0x20 && c != 0x7f && strings.IndexByte(`,()"\{}`, c) < 0
}

func isIdentChar(c byte, first bool) bool {
	if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
		return true
	}
	return !first && c >= '0' && c <= '9'
}
