package emaildesigns

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
)

// MaxDesignBytes is the largest stored design. A design is words and settings, with pictures held
// by address, so a real one is a few kilobytes.
const MaxDesignBytes = 256 << 10

// The email's width in pixels.
const (
	minWidth = 480
	maxWidth = 680
)

var colourPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// The stored design. A nil field was missing or null, which an empty value is not.
type storedDesign struct {
	Subject  *string   `json:"subject"`
	Settings *settings `json:"settings"`
	Blocks   []*block  `json:"blocks"`
}

type settings struct {
	Background *string `json:"background"`
	// Font is one of the renderer's fixed list, which its own check enforces when a design is published.
	Font  *string `json:"font"`
	Width *int    `json:"width"`
}

// block is one entry of a `Blocks<>` column: its name and its fields.
type block struct {
	Type string                     `json:"type"`
	Data map[string]json.RawMessage `json:"data"`
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalidDesign}, args...)...)
}

// checkShape refuses anything that is not a stored design.
func checkShape(raw json.RawMessage) error {
	if len(raw) == 0 {
		return invalid("it is missing")
	}
	if len(raw) > MaxDesignBytes {
		return invalid("it is larger than %d KiB", MaxDesignBytes>>10)
	}
	var d storedDesign
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return invalid("%v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return invalid("there is text after the design")
	}
	if d.Subject == nil || d.Settings == nil || d.Blocks == nil {
		return invalid("it needs a subject, settings and blocks")
	}
	if err := d.Settings.check(); err != nil {
		return err
	}
	for i, b := range d.Blocks {
		if b == nil || b.Type == "" || b.Data == nil {
			return invalid("block %d needs a type and data", i+1)
		}
	}
	return nil
}

func (s *settings) check() error {
	if s.Background != nil && !colourPattern.MatchString(*s.Background) {
		return invalid("the background must be a colour such as #ffffff")
	}
	if s.Font != nil && *s.Font == "" {
		return invalid("the font is empty")
	}
	if s.Width != nil && (*s.Width < minWidth || *s.Width > maxWidth) {
		return invalid("the width must be from %d to %d", minWidth, maxWidth)
	}
	return nil
}
