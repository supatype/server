// Package emaildesigns keeps a project's email designs in the `email` schema: the published design of
// each email, its saved versions, and the admin API Studio edits them through. Only a published
// design is ever given to the sender.
package emaildesigns

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// KeptVersions is how many of an email's newest saved versions are kept. The published version is
// kept as well, however old it is.
const KeptVersions = 50

// Errors the store and the service answer with.
var (
	ErrNotFound      = errors.New("no such email design")
	ErrNotPublished  = errors.New("this email has no published design")
	ErrNotDeclared   = errors.New("this project declares no email with that name, so its design cannot be changed")
	ErrInvalidDesign = errors.New("invalid design")
	ErrOff           = errors.New("emails are off")
	// ErrStarting says, beside ErrOff, that the store has not been tried yet and soon will be.
	ErrStarting = errors.New("they are starting, try again in a moment")
)

// ConflictError says a newer version was saved than the one the editor started from.
type ConflictError struct{ Latest int }

func (e *ConflictError) Error() string {
	return fmt.Sprintf("the design changed since you opened it: the newest version is %d", e.Latest)
}

// Version is one saved design. Saved versions are never edited.
type Version struct {
	Version      int             `json:"version"`
	Design       json.RawMessage `json:"design,omitempty"`
	CreatedAt    time.Time       `json:"createdAt"`
	CreatedBy    *string         `json:"createdBy"`
	RestoredFrom *int            `json:"restoredFrom"`
	Live         bool            `json:"live"`
}

// Published is the design that is sent.
type Published struct {
	Version     int             `json:"version"`
	Design      json.RawMessage `json:"design"`
	PublishedAt time.Time       `json:"publishedAt"`
	PublishedBy *string         `json:"publishedBy"`
}

// State is where an email's stored design stands.
type State struct {
	// DraftVersion is the newest saved version, or 0 when nothing is saved.
	DraftVersion int        `json:"draftVersion"`
	LiveVersion  *int       `json:"liveVersion"`
	PublishedAt  *time.Time `json:"publishedAt"`
	PublishedBy  *string    `json:"publishedBy"`
	UpdatedAt    *time.Time `json:"updatedAt"`
	// Unpublished says the newest saved version is not the one being sent.
	Unpublished bool `json:"unpublished"`
}

// Summary is one email in the list: what the project declares and what is stored.
type Summary struct {
	Name     string   `json:"name"`
	Declared bool     `json:"declared"`
	Model    string   `json:"model"`
	Table    string   `json:"table"`
	Events   []string `json:"events"`
	Details  []string `json:"details"`
	State
}

// Detail is one email with its newest version and its published design.
type Detail struct {
	Summary
	Draft     *Version   `json:"draft"`
	Published *Published `json:"live"`
}
