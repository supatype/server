package changelog

import (
	"context"
	"encoding/json"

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
			changes = append(changes, WebhookChange(c))
		}
		if len(changes) > 0 {
			out = append(out, WebhookTxn{CommitLSN: txn.CommitLSN, Changes: changes})
		}
	}
	return out
}
