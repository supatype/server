package changelog

import (
	"context"
	"encoding/json"

	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/proxy"
)

// WebhookChange is one row change on a table a schema-declared webhook watches.
type WebhookChange struct {
	Schema string
	Table  string
	Op     string
	Row    map[string]json.RawMessage
	Old    map[string]json.RawMessage
	Key    []string
}

// WebhookTxn is one committed transaction reduced to the row changes a webhook needs, in commit
// order. A transaction with many changes is handed over in several of these. A fold must be safe to
// see the same transaction twice, as the content rebuild fold is: the slot re-reads a batch when a
// process dies before advancing it.
type WebhookTxn struct {
	CommitLSN string
	// First is how many of the transaction's changes were handed over before these, so a change can be
	// numbered within its transaction whichever hand-over it is in.
	First   int
	Changes []WebhookChange
}

// WebhookFoldFunc takes changes on webhook-watched tables, a bounded number at a time, so one batch or
// one transaction may come in several calls. An error holds the slot where it is.
type WebhookFoldFunc func(ctx context.Context, txns []WebhookTxn) error

// watchedTable says whether a table of the project's schema has an entry in declared.
func watchedTable[M ~map[string]V, V any](declared M, schema, wantSchema, table string) bool {
	_, ok := declared[table]
	return ok && schema == wantSchema
}

const (
	// webhookChunkRows and webhookChunkBytes bound one hand-over, so the rows of a large save are not
	// all in memory at once.
	webhookChunkRows  = 500
	webhookChunkBytes = 1 << 20
)

// webhookChunks gathers watched changes and hands them over a bounded number at a time.
type webhookChunks struct {
	send        func([]WebhookTxn) error
	txns        []WebhookTxn
	rows, bytes int
}

func (w *webhookChunks) add(lsn string, n int, c WebhookChange, size int) error {
	if w.rows >= webhookChunkRows || (w.rows > 0 && w.bytes+size > webhookChunkBytes) {
		if err := w.flush(); err != nil {
			return err
		}
	}
	if last := len(w.txns) - 1; last < 0 || w.txns[last].CommitLSN != lsn {
		w.txns = append(w.txns, WebhookTxn{CommitLSN: lsn, First: n})
	}
	txn := &w.txns[len(w.txns)-1]
	txn.Changes = append(txn.Changes, c)
	w.rows++
	w.bytes += size
	return nil
}

func (w *webhookChunks) flush() error {
	if w.rows == 0 {
		return nil
	}
	txns := w.txns
	w.txns, w.rows, w.bytes = nil, 0, 0
	return w.send(txns)
}

// eachWebhookChunk hands send the batch's webhook-watched changes, a bounded number at a time.
// shapes decide whether restricted columns may travel in a delivery. The same per-event opt-in an
// after hook uses applies here: an insert or update is shown the afterChange columns setting, and a
// delete the afterDelete one.
func (b *batch) eachWebhookChunk(webhooks proxy.Webhooks, schema string, shapes modelhooks.ShapeFunc, send func([]WebhookTxn) error) error {
	watched := func(from, table string) bool { return watchedTable(webhooks, from, schema, table) }
	return b.eachRowChunk(watched, shapes, send)
}

// eachRowChunk hands send the changes on watched tables of every transaction that did not ask to be
// skipped, a bounded number at a time. With no shapes the rows travel whole.
func (b *batch) eachRowChunk(watches func(schema, table string) bool, shapes modelhooks.ShapeFunc, send func([]WebhookTxn) error) error {
	chunks := webhookChunks{send: send}
	for _, txn := range b.txns {
		if txn.Skipped() {
			continue
		}
		n := 0
		watched := func(i int) bool {
			return watches(txn.Sections[i].Schema, txn.Sections[i].Table)
		}
		err := b.each(txn, watched, func(c Change, size int) error {
			change := WebhookChange(c)
			stripWebhookChange(&change, shapes)
			n++
			return chunks.add(txn.CommitLSN, n-1, change, size)
		})
		if err != nil {
			return err
		}
	}
	return chunks.flush()
}

// stripWebhookChange removes the table's restricted columns from a change's row copies unless the
// event opted in to every column.
func stripWebhookChange(change *WebhookChange, shapes modelhooks.ShapeFunc) {
	if shapes == nil {
		return
	}
	shape, known := shapes(change.Table)
	if !known {
		return
	}
	event := modelhooks.EventAfterChange
	if change.Op == "delete" {
		event = modelhooks.EventAfterDelete
	}
	if change.Row != nil {
		change.Row = shape.Strip(event, change.Row)
	}
	if change.Old != nil {
		change.Old = shape.Strip(event, change.Old)
	}
}
