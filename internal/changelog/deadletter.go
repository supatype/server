package changelog

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

const (
	// MaxStoredPayload is the largest payload a dead letter keeps. A larger one is recorded without
	// its payload, which makes it discardable but not replayable.
	MaxStoredPayload = 1 << 20
	// maxStoredError bounds the last error, which comes from a hook's own failure text.
	maxStoredError = 2000
	// maxRowKeys bounds how many rows' primary keys one dead letter names.
	maxRowKeys = 20
	// DefaultListLimit and MaxListLimit bound one page of a listing.
	DefaultListLimit = 50
	MaxListLimit     = 200
	// MaxReplayBatch is the most dead letters one replay request runs, so a request cannot outlive
	// its caller. The report says when more matched.
	MaxReplayBatch = 100
)

// DeadLetter is an after-hook delivery that used up its retries.
type DeadLetter struct {
	ID         int64  `json:"id"`
	DeliveryID string `json:"deliveryId"`
	Function   string `json:"function"`
	Event      string `json:"event"`
	Schema     string `json:"schema"`
	Table      string `json:"table"`
	Operation  string `json:"operation"`
	// RowKeys is the primary key of up to maxRowKeys of the rows the delivery was for.
	RowKeys       json.RawMessage `json:"rowKeys"`
	TimeoutMs     int             `json:"timeoutMs"`
	OnUnavailable string          `json:"onUnavailable,omitempty"`
	Depth         int             `json:"depth"`
	// Payload is what the hook was sent. Left out of listings, which can be large.
	Payload        json.RawMessage `json:"-"`
	PayloadBytes   int             `json:"payloadBytes"`
	PayloadDropped bool            `json:"payloadDropped"`
	Attempts       int             `json:"attempts"`
	LastError      string          `json:"lastError"`
	FirstFailedAt  time.Time       `json:"firstFailedAt"`
	LastFailedAt   time.Time       `json:"lastFailedAt"`
}

// Selector says which dead letters an action is for: the named ids, or every one of a function.
type Selector struct {
	IDs      []int64
	Function string
}

// ErrNoSelector is returned for a selector that names neither ids nor a function, because an action
// on every dead letter of every hook is never what a caller meant to ask for by leaving both out.
var ErrNoSelector = errors.New("name the dead letters by id, or by the hook's function")

// Validate refuses an empty selector.
func (s Selector) Validate() error {
	if len(s.IDs) == 0 && s.Function == "" {
		return ErrNoSelector
	}
	return nil
}

// ListFilter narrows a listing. Results are oldest first, by id, and After is the last id of the
// previous page.
type ListFilter struct {
	Function string
	Table    string
	After    int64
	Limit    int
}

// Bounded returns the filter with its limit inside the allowed range. It is the one place the page
// size is settled: callers bound the filter once, and the store reads the limit as given.
func (f ListFilter) Bounded() ListFilter {
	switch {
	case f.Limit <= 0:
		f.Limit = DefaultListLimit
	case f.Limit > MaxListLimit:
		f.Limit = MaxListLimit
	}
	return f
}

// DeadLetterStore keeps dead letters.
type DeadLetterStore interface {
	// Save records a delivery that gave up. One already recorded has its attempts added to.
	Save(ctx context.Context, d DeadLetter) error
	// List returns one page, without payloads.
	List(ctx context.Context, f ListFilter) ([]DeadLetter, error)
	// Select returns up to limit dead letters, oldest first, without payloads.
	Select(ctx context.Context, s Selector, limit int) ([]DeadLetter, error)
	// Payload returns what one dead letter's hook was sent, or ErrDeadLetterGone.
	Payload(ctx context.Context, id int64) (json.RawMessage, error)
	// RecordFailure counts one more failed attempt and keeps the reason.
	RecordFailure(ctx context.Context, id int64, reason string) error
	// Delete removes the selected dead letters and returns how many were there.
	Delete(ctx context.Context, s Selector) (int64, error)
}

// ErrDeadLetterGone is returned for a dead letter that is no longer stored, say because it was
// discarded after a replay chose it.
var ErrDeadLetterGone = errors.New("the dead letter is gone")

// newDeadLetter describes a delivery that gave up after attempts calls, the last failing for reason.
func newDeadLetter(d Delivery, attempts int, reason string) DeadLetter {
	keys := d.RowKeys
	if len(keys) == 0 || string(keys) == "null" {
		keys = json.RawMessage("[]")
	}
	dl := DeadLetter{
		DeliveryID: d.DeliveryID, Function: d.Function, Event: d.Event,
		Schema: d.Schema, Table: d.Table, Operation: d.Operation, RowKeys: keys,
		TimeoutMs: d.View.TimeoutMs, OnUnavailable: d.View.OnUnavailable, Depth: d.Depth,
		PayloadBytes: len(d.Body), Attempts: attempts, LastError: clip(reason, maxStoredError),
	}
	if len(d.Body) <= MaxStoredPayload {
		dl.Payload = d.Body
	} else {
		dl.PayloadDropped = true
	}
	return dl
}

// clip cuts s to at most n bytes, on a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut]
}
