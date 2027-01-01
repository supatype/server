// Package emailrender draws a transactional email from a saved design: HTML, plain text and a
// subject. `@supatype/shared/email` draws the same bytes from the same design, so that the editor
// shows what is sent. The two share blocks.json and the sample emails in testdata.
//
// A template cannot run code. It is a small part of Handlebars: a field, `if`, and a fixed list of
// filters. Filling takes two passes, and a record value is never read for tags.
package emailrender

// Kind says why an email could not be drawn.
type Kind string

const (
	KindBadDesign       Kind = "bad_design"
	KindBadLink         Kind = "bad_link"
	KindBadTemplate     Kind = "bad_template"
	KindBadValue        Kind = "bad_value"
	KindTooLarge        Kind = "too_large"
	KindTooManyBlocks   Kind = "too_many_blocks"
	KindUnknownBlock    Kind = "unknown_block"
	KindUnknownMergeTag Kind = "unknown_merge_tag"
)

// Error is a refusal to draw an email. Detail is the merge tag, block type or link at fault.
type Error struct {
	Kind   Kind
	Detail string
}

func (e *Error) Error() string { return string(e.Kind) + ": " + e.Detail }
