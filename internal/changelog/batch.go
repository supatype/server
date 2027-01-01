package changelog

import (
	"encoding/json"
	"fmt"
)

// batch is what one read of the slot found: the transactions, and their row changes in a spool, so
// the rows of a large save are never all in memory.
type batch struct {
	txns    []*Txn
	changes *spool
	// last is the LSN to move the slot to once the batch is handled, or "" when it is empty.
	last string
}

// storedChange is a row change as the spool holds it. What is the same for every change of a section
// is on the section.
type storedChange struct {
	Row map[string]json.RawMessage `json:"r,omitempty"`
	Old map[string]json.RawMessage `json:"o,omitempty"`
}

// each hands fn a transaction's changes in the sections want accepts, in the order they were made,
// each with its size in the spool.
func (b *batch) each(txn *Txn, want func(section int) bool, fn func(c Change, size int) error) error {
	return b.changes.read(txn.from, txn.to, want, func(tag int, rec []byte) error {
		var stored storedChange
		if err := json.Unmarshal(rec, &stored); err != nil {
			return fmt.Errorf("reading a change back: %w", err)
		}
		s := txn.Sections[tag]
		return fn(Change{Schema: s.Schema, Table: s.Table, Op: s.Op, Key: s.Key, Row: stored.Row, Old: stored.Old}, len(rec))
	})
}

func (b *batch) close() { b.changes.close() }
