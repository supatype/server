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
// order. A fold must be safe to see the same transaction twice, as the content rebuild fold is: the
// slot re-reads a batch when a process dies before advancing it.
type WebhookTxn struct {
	CommitLSN string
	Changes   []WebhookChange
}

// WebhookFoldFunc takes the transactions of one batch that touched a webhook-watched table. An
// error holds the slot where it is.
type WebhookFoldFunc func(ctx context.Context, txns []WebhookTxn) error

func watchedWebhook(webhooks proxy.Webhooks, schema, wantSchema, table string) bool {
	if schema != wantSchema {
		return false
	}
	_, ok := webhooks[table]
	return ok
}

func webhookFolds(txns []*Txn, webhooks proxy.Webhooks, schema string) []WebhookTxn {
	return webhookFoldsShaped(txns, webhooks, schema, nil)
}

// webhookFoldsShaped is webhookFolds with the table shapes that decide whether restricted columns
// may travel in a delivery. The same per-event opt-in an after hook uses applies here: an insert or
// update is shown the afterChange columns setting, and a delete the afterDelete one.
func webhookFoldsShaped(txns []*Txn, webhooks proxy.Webhooks, schema string, shapes modelhooks.ShapeFunc) []WebhookTxn {
	var out []WebhookTxn
	for _, txn := range txns {
		if txn.Skipped() {
			continue
		}
		var changes []WebhookChange
		for _, c := range txn.Changes {
			if !watchedWebhook(webhooks, c.Schema, schema, c.Table) {
				continue
			}
			change := WebhookChange(c)
			stripWebhookChange(&change, shapes)
			changes = append(changes, change)
		}
		if len(changes) > 0 {
			out = append(out, WebhookTxn{CommitLSN: txn.CommitLSN, Changes: changes})
		}
	}
	return out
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
