package emailrender

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"math"
	"strconv"
)

// Options is what an email is drawn with, beside its design.
type Options struct {
	// Tags are the merge tags this email may use. Any other name stops the render.
	Tags []string
	// Values holds the record's value for each tag. A missing one fills as nothing. Decode numbers as
	// json.Number, so a large id is not rounded.
	Values map[string]any
	// PictureURL gives the public address of a stored picture.
	PictureURL PictureURL
	// Blocks are blocks beside the built in ones. A name of theirs takes the place of a built in one.
	Blocks []Block
}

// Email is a drawn email.
type Email struct {
	Subject string
	HTML    string
	Text    string
}

type render struct {
	filler
	blocks map[string]compiledBlock
	// shared is what the renderer itself tells every template. It wins over a saved setting.
	shared     map[string]any
	html, body output
}

func decodeDesign(design []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(design))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, &Error{KindBadDesign, "design"}
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, &Error{KindBadDesign, "design"}
	}
	return object(value, "design")
}

func object(value any, what string) (map[string]any, error) {
	if value == nil {
		return map[string]any{}, nil
	}
	typed, ok := value.(map[string]any)
	if !ok {
		return nil, &Error{KindBadDesign, what}
	}
	return typed, nil
}

func blockList(value any) ([]any, error) {
	if value == nil {
		return nil, nil
	}
	list, ok := value.([]any)
	if !ok {
		return nil, &Error{KindBadDesign, "blocks"}
	}
	if len(list) > builtin.limits.Blocks {
		return nil, &Error{KindTooManyBlocks, strconv.Itoa(len(list))}
	}
	return list, nil
}

func (r *render) subject(value any) (string, error) {
	if _, ok := value.(string); value != nil && !ok {
		return "", &Error{KindBadDesign, "subject"}
	}
	out := output{max: builtin.limits.SubjectBytes}
	r.addPiece(&out, piece{textPiece, r.text(value, "subject")}, textMode)
	return trimEdges(oneLine(out.out.String())), r.err
}

func emailWidth(value any) int {
	number, ok := value.(json.Number)
	if !ok {
		return 600
	}
	width, err := number.Float64()
	if err != nil || width != math.Trunc(width) || width < 480 || width > 680 {
		return 600
	}
	return int(width)
}

// sharedSettings are the email's own settings, as every template reads them.
func sharedSettings(settings map[string]any) map[string]any {
	name, _ := settings["font"].(string)
	family, ok := builtin.fonts[name]
	if !ok {
		family = builtin.fonts["arial"]
	}
	width := emailWidth(settings["width"])
	return map[string]any{
		"emailBackground": settings["background"],
		"emailWidth":      json.Number(strconv.Itoa(width)),
		"contentWidth":    json.Number(strconv.Itoa(width - 64)),
		"columnWidth":     json.Number(strconv.Itoa((width - 64) / 2)),
		"emailFont":       family,
	}
}

func (r *render) draw(o *output, nodes []*node, data map[string]any, m mode) {
	r.fill(nodes, data, func(p piece) { r.addPiece(o, p, m) })
}

func (r *render) addText(nodes []*node, data map[string]any) {
	part := output{max: builtin.limits.OutputBytes}
	r.draw(&part, nodes, data, textMode)
	text := trimEdges(part.out.String())
	if text == "" {
		return
	}
	if r.body.out.Len() > 0 {
		text = "\n\n" + text
	}
	r.add(&r.body, text)
}

func (r *render) block(entry any) {
	fields, ok := entry.(map[string]any)
	if !ok {
		r.fail(&Error{KindBadDesign, "blocks"})
		return
	}
	name, _ := fields["type"].(string)
	block, known := r.blocks[name]
	// An unknown block is never left out of a sent email.
	if !known {
		r.fail(&Error{KindUnknownBlock, name})
		return
	}
	saved, err := object(fields["data"], "data")
	if err != nil {
		r.fail(err)
		return
	}
	data := maps.Clone(saved)
	maps.Copy(data, r.shared)
	r.draw(&r.html, builtin.row.before, data, htmlMode)
	r.draw(&r.html, block.html, data, htmlMode)
	r.draw(&r.html, builtin.row.after, data, htmlMode)
	r.addText(block.text, data)
}

func newRender(options Options) *render {
	limit := builtin.limits.OutputBytes
	return &render{
		filler: filler{
			pictureURL: options.PictureURL,
			maxBytes:   limit,
			tags:       options.Tags,
			values:     options.Values,
			read:       map[string]string{},
		},
		blocks: builtin.compiled,
		html:   output{max: limit},
		body:   output{max: limit},
	}
}

func (r *render) addBlocks(blocks []Block) error {
	if blocks == nil {
		return nil
	}
	compiled, err := compileBlocks(blocks, builtin.limits)
	if err != nil {
		return err
	}
	r.blocks = maps.Clone(builtin.compiled)
	maps.Copy(r.blocks, compiled)
	return nil
}

// frame draws the whole email around its blocks.
func (r *render) frame(list []any, subject string) {
	data := maps.Clone(r.shared)
	data["subject"] = filled(subject)
	r.draw(&r.html, builtin.frame.before, data, htmlMode)
	for _, entry := range list {
		if r.err != nil {
			return
		}
		r.block(entry)
	}
	r.draw(&r.html, builtin.frame.after, r.shared, htmlMode)
}

// Render draws the email a design describes. The design is the stored JSON: a subject, settings and
// blocks. The error is an *Error.
func Render(design []byte, options Options) (Email, error) {
	parsed, err := decodeDesign(design)
	if err != nil {
		return Email{}, err
	}
	list, err := blockList(parsed["blocks"])
	if err != nil {
		return Email{}, err
	}
	r := newRender(options)
	subject, err := r.subject(parsed["subject"])
	if err != nil {
		return Email{}, err
	}
	if err := r.addBlocks(options.Blocks); err != nil {
		return Email{}, err
	}
	settings, err := object(parsed["settings"], "settings")
	if err != nil {
		return Email{}, err
	}
	r.shared = sharedSettings(settings)
	r.frame(list, subject)
	if r.err != nil {
		return Email{}, r.err
	}
	return Email{Subject: subject, HTML: r.html.out.String(), Text: r.body.out.String()}, nil
}

// Check says whether a design can be published for an email that may use tags: it draws with no
// values, so an unknown block or merge tag, or a link that cannot be used, is refused before anything
// is sent. Render falls back to Arial for a font it does not have, and Check names it.
func Check(design []byte, tags []string) error {
	if _, err := Render(design, Options{Tags: tags}); err != nil {
		return err
	}
	var saved struct {
		Settings struct {
			Font any `json:"font"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(design, &saved); err != nil {
		return &Error{KindBadDesign, "design"}
	}
	if saved.Settings.Font == nil {
		return nil
	}
	name, _ := saved.Settings.Font.(string)
	if _, known := builtin.fonts[name]; !known {
		return &Error{KindBadDesign, "font"}
	}
	return nil
}
