package emailrender

import (
	"regexp"
	"slices"
	"strings"
)

type nodeKind int

const (
	literalNode nodeKind = iota
	placeNode
	ifNode
)

type node struct {
	kind   nodeKind
	text   string
	filter string
	field  string
	args   []string
	// picture marks a condition whose branch draws the field as a picture.
	picture         bool
	then, otherwise []*node
}

type openIf struct {
	node   *node
	inElse bool
}

type parser struct {
	root     []*node
	open     []openIf
	maxDepth int
}

var (
	// editorMark is what only an editor reads, so a template here drops it once, when it is parsed.
	editorMark   = regexp.MustCompile(` data-supatype-[a-z-]+="[^"]*"`)
	fieldPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	filterNames  = []string{"text", "lines", "url", "image", "color", "align", "size"}
	arguments    = map[string][]*regexp.Regexp{
		"color": {regexp.MustCompile(`^"#[0-9a-fA-F]{6}"$`)},
		"align": {regexp.MustCompile(`^"(left|center|right)"$`)},
		"size":  {regexp.MustCompile(`^[0-9]{1,4}$`), regexp.MustCompile(`^[0-9]{1,4}$`)},
	}
)

func refuse(what string) error { return &Error{KindBadTemplate, what} }

func fieldName(token, tag string) (string, error) {
	if !fieldPattern.MatchString(token) || token == "else" || token == "if" {
		return "", refuse(tag)
	}
	return token, nil
}

func placeholder(tokens []string, tag string) (*node, error) {
	if len(tokens) == 0 {
		return nil, refuse(tag)
	}
	if len(tokens) == 1 {
		field, err := fieldName(tokens[0], tag)
		return &node{kind: placeNode, filter: "text", field: field}, err
	}
	filter, args := tokens[0], tokens[2:]
	allowed := arguments[filter]
	if filter == "text" || !slices.Contains(filterNames, filter) || len(args) > len(allowed) {
		return nil, refuse(tag)
	}
	literals := make([]string, len(args))
	for i, arg := range args {
		if !allowed[i].MatchString(arg) {
			return nil, refuse(tag)
		}
		literals[i] = strings.ReplaceAll(arg, `"`, "")
	}
	field, err := fieldName(tokens[1], tag)
	return &node{kind: placeNode, filter: filter, field: field, args: literals}, err
}

func (p *parser) add(n *node) {
	if len(p.open) == 0 {
		p.root = append(p.root, n)
		return
	}
	top := p.open[len(p.open)-1]
	if top.inElse {
		top.node.otherwise = append(top.node.otherwise, n)
	} else {
		top.node.then = append(top.node.then, n)
	}
}

func (p *parser) openIf(tokens []string, tag string) error {
	if len(tokens) != 2 {
		return refuse(tag)
	}
	field, err := fieldName(tokens[1], tag)
	if err != nil {
		return err
	}
	n := &node{kind: ifNode, field: field}
	p.add(n)
	p.open = append(p.open, openIf{node: n})
	if len(p.open) > p.maxDepth {
		return refuse("too many nested {{#if}}")
	}
	return nil
}

func (p *parser) addPlaceholder(tokens []string, tag string) error {
	n, err := placeholder(tokens, tag)
	if err != nil {
		return err
	}
	p.add(n)
	if n.filter == "image" {
		for _, open := range p.open {
			if open.node.field == n.field {
				open.node.picture = true
			}
		}
	}
	return nil
}

func (p *parser) readTag(tag string) error {
	tokens := slices.DeleteFunc(strings.Split(tag, " "), func(token string) bool { return token == "" })
	first, alone := "", ""
	if len(tokens) > 0 {
		first = tokens[0]
	}
	if len(tokens) == 1 {
		alone = first
	}
	switch {
	case first == "#if":
		return p.openIf(tokens, tag)
	case alone == "else":
		if len(p.open) == 0 || p.open[len(p.open)-1].inElse {
			return refuse("{{else}} without {{#if}}")
		}
		p.open[len(p.open)-1].inElse = true
	case alone == "/if":
		if len(p.open) == 0 {
			return refuse("{{/if}} without {{#if}}")
		}
		p.open = p.open[:len(p.open)-1]
	default:
		return p.addPlaceholder(tokens, tag)
	}
	return nil
}

func (p *parser) literal(text string) error {
	if strings.Contains(text, "}}") {
		return refuse("}} without {{")
	}
	if text = editorMark.ReplaceAllLiteralString(text, ""); text != "" {
		p.add(&node{kind: literalNode, text: text})
	}
	return nil
}

// tagAt reads the tag that opens at the start of rest, and says how many bytes it takes.
func (p *parser) tagAt(rest string) (int, error) {
	end := strings.Index(rest[2:], "}}")
	if end < 0 || strings.ContainsAny(rest[2:2+end], "{}") {
		return 0, refuse(firstUnits(rest, 40))
	}
	return end + 4, p.readTag(rest[2 : 2+end])
}

func parseTemplate(template string, l limits) ([]*node, error) {
	if len(template) > l.TemplateBytes {
		return nil, refuse("the template is too long")
	}
	p := &parser{maxDepth: l.Depth}
	at := 0
	for {
		start := strings.Index(template[at:], "{{")
		if start < 0 {
			break
		}
		start += at
		if err := p.literal(template[at:start]); err != nil {
			return nil, err
		}
		size, err := p.tagAt(template[start:])
		if err != nil {
			return nil, err
		}
		at = start + size
	}
	if err := p.literal(template[at:]); err != nil {
		return nil, err
	}
	if len(p.open) > 0 {
		return nil, refuse("{{#if}} without {{/if}}")
	}
	return p.root, nil
}

// firstUnits is the first n characters, for naming an unclosed tag.
func firstUnits(value string, n int) string {
	runes := []rune(value)
	return string(runes[:min(n, len(runes))])
}
