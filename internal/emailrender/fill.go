package emailrender

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// PictureURL is the public address of a stored picture, or false where there is none.
type PictureURL func(bucket, path string) (string, bool)

// filled is text whose merge tags are already filled, so a template writes it without reading them
// again.
type filled string

type pieceKind int

const (
	readyPiece  pieceKind = iota // finished output
	filledPiece                  // only needs escaping
	textPiece                    // typed by a person, merge tags and all
	linesPiece
	urlPiece
)

type piece struct {
	kind  pieceKind
	value string
}

type mode int

const (
	htmlMode mode = iota
	textMode
)

// filler carries what both passes need. The first refusal is kept and the rest of the work is
// thrown away with it.
type filler struct {
	pictureURL PictureURL
	maxBytes   int
	tags       []string
	values     map[string]any
	read       map[string]string
	err        error
}

func (f *filler) fail(err error) {
	if f.err == nil {
		f.err = err
	}
}

func (f *filler) text(value any, name string) string {
	text, err := valueText(value, name, f.maxBytes)
	if err != nil {
		f.fail(err)
	}
	return text
}

// mergeValue is the text of a merge tag's value.
func (f *filler) mergeValue(name string) string {
	if !slices.Contains(f.tags, name) {
		f.fail(&Error{KindUnknownMergeTag, name})
		return ""
	}
	if known, ok := f.read[name]; ok {
		return known
	}
	text := f.text(f.values[name], name)
	f.read[name] = text
	return text
}

// pictureAddress is the address of the picture a setting holds, or "" where it cannot be shown.
func (f *filler) pictureAddress(value any) string {
	ref, ok := value.(map[string]any)
	if !ok || f.pictureURL == nil {
		return ""
	}
	bucket, bucketOK := ref["bucket"].(string)
	path, pathOK := ref["path"].(string)
	if !bucketOK || !pathOK || path == "" {
		return ""
	}
	url, found := f.pictureURL(cleanText(bucket), cleanText(path))
	if !found || !pictureWeb.MatchString(url) {
		return ""
	}
	return url
}

func (f *filler) truthy(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return typed != ""
	case json.Number:
		number, err := typed.Float64()
		return err != nil || number != 0
	case []any:
		return len(typed) > 0
	case map[string]any:
		return f.pictureAddress(typed) != ""
	default:
		return true
	}
}

// setting is a saved setting as a string: anything that is not plain data is treated as unset.
func (f *filler) setting(value any, name string) string {
	switch value.(type) {
	case nil, map[string]any, []any, filled:
		return ""
	}
	// A saved number is read by the editor as a browser reads it, so one it cannot hold exactly is
	// refused. A record value keeps every digit.
	if number, ok := value.(json.Number); ok && !exact(number) {
		f.fail(&Error{KindBadValue, name})
		return ""
	}
	return f.text(value, name)
}

var (
	colorValue = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	alignValue = regexp.MustCompile(`^(left|center|right)$`)
	sizeValue  = regexp.MustCompile(`^[0-9]{1,4}$`)
	editorMark = regexp.MustCompile(` data-supatype-[a-z-]+="[^"]*"`)
)

func argument(args []string, at int, fallback string) string {
	if at < len(args) {
		return args[at]
	}
	return fallback
}

func pick(value string, allowed *regexp.Regexp, fallback string) piece {
	if allowed.MatchString(value) {
		return piece{readyPiece, value}
	}
	return piece{readyPiece, fallback}
}

func sized(value string, args []string) piece {
	limit, _ := strconv.Atoi(argument(args, 1, "600"))
	if size, err := strconv.Atoi(value); err == nil && sizeValue.MatchString(value) && size <= limit {
		return piece{readyPiece, strconv.Itoa(size)}
	}
	return piece{readyPiece, argument(args, 0, "0")}
}

func (f *filler) link(typed string) piece {
	address, ok := linkAddress(typed)
	if !ok {
		f.fail(&Error{KindBadLink, typed})
	}
	return piece{urlPiece, address}
}

func (f *filler) place(n *node, data map[string]any) piece {
	value := data[n.field]
	if n.filter == "image" {
		return piece{readyPiece, escapeHTML(f.pictureAddress(value))}
	}
	if done, ok := value.(filled); ok && (n.filter == "text" || n.filter == "lines") {
		return piece{filledPiece, string(done)}
	}
	typed := f.setting(value, n.field)
	switch n.filter {
	case "lines":
		return piece{linesPiece, typed}
	case "url":
		return f.link(typed)
	case "color":
		return pick(typed, colorValue, argument(n.args, 0, "#18181b"))
	case "align":
		return pick(typed, alignValue, argument(n.args, 0, "left"))
	case "size":
		return sized(typed, n.args)
	default:
		return piece{textPiece, typed}
	}
}

// fill is pass one: a template filled from a block's saved settings. A piece is handed on as it is
// made, so a template cannot pile up more than is written.
func (f *filler) fill(nodes []*node, data map[string]any, emit func(piece)) {
	for _, n := range nodes {
		if f.err != nil {
			return
		}
		switch n.kind {
		case literalNode:
			emit(piece{readyPiece, editorMark.ReplaceAllLiteralString(n.text, "")})
		case placeNode:
			emit(f.place(n, data))
		case ifNode:
			value := data[n.field]
			shown := f.truthy(value)
			if n.picture {
				shown = f.pictureAddress(value) != ""
			}
			if shown {
				f.fill(n.then, data, emit)
			} else {
				f.fill(n.otherwise, data, emit)
			}
		}
	}
}

// output collects what is written and stops as soon as it is over the limit, before a huge email is
// built.
type output struct {
	out strings.Builder
	max int
}

func (f *filler) add(o *output, part string) {
	if f.err != nil {
		return
	}
	if o.out.Len()+len(part) > o.max {
		f.fail(&Error{KindTooLarge, "output"})
		return
	}
	o.out.WriteString(part)
}

// addTyped writes what a person typed, filling its merge tags.
func (f *filler) addTyped(o *output, typed string, write, writeValue func(string) string) {
	at := 0
	for _, match := range mergeTag.FindAllStringIndex(typed, -1) {
		if f.err != nil {
			return
		}
		f.add(o, write(typed[at:match[0]]))
		f.add(o, writeValue(f.mergeValue(tagName(typed[match[0]:match[1]]))))
		at = match[1]
	}
	f.add(o, write(typed[at:]))
}

func (f *filler) addPiece(o *output, p piece, m mode) {
	escape := func(value string) string { return value }
	breaks := "\n"
	if m == htmlMode {
		escape, breaks = escapeHTML, "<br>"
	}
	switch p.kind {
	case readyPiece:
		f.add(o, p.value)
	case filledPiece:
		f.add(o, escape(p.value))
	case urlPiece:
		f.addTyped(o, p.value, escape, func(value string) string { return escape(encodePart(value)) })
	case linesPiece:
		shape := func(text string) string { return strings.ReplaceAll(escape(text), "\n", breaks) }
		f.addTyped(o, p.value, shape, shape)
	case textPiece:
		shape := func(text string) string { return escape(oneLine(text)) }
		f.addTyped(o, p.value, shape, shape)
	}
}
