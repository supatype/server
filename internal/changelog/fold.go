package changelog

import (
	"context"

	"github.com/supatype/server/internal/proxy"
)

// OpCounts is how many rows of each operation a transaction changed on one table.
type OpCounts struct {
	Insert int `json:"insert"`
	Update int `json:"update"`
	Delete int `json:"delete"`
}

// FoldTxn is one committed transaction reduced to what a content rebuild needs: where it committed
// and, per watched table, how many rows it inserted, updated and deleted. Never a row or an id.
type FoldTxn struct {
	CommitLSN string
	Tables    map[string]OpCounts
}

// FoldFunc takes the transactions of one batch that touched a watched table, in commit order. It
// must be safe to see a transaction twice (a crash between the fold and the slot's move re-reads the
// batch), and the CommitLSN is how it tells. An error holds the slot where it is.
type FoldFunc func(ctx context.Context, txns []FoldTxn) error

// watchedRebuild reports whether a table's committed changes feed a content rebuild.
func watchedRebuild(rebuild map[string]proxy.TableSiteRebuild, schema, wantSchema, table string) bool {
	if schema != wantSchema {
		return false
	}
	_, ok := rebuild[table]
	return ok
}

// foldTxn counts a transaction's changes on watched tables, or returns false when it has none or asked
// to be skipped (a seed or data migration). Drafts live in <table>_versions, which is not watched.
func foldTxn(txn *Txn, rebuild map[string]proxy.TableSiteRebuild, schema string) (FoldTxn, bool) {
	if txn.Skipped() {
		return FoldTxn{}, false
	}
	out := FoldTxn{CommitLSN: txn.CommitLSN, Tables: map[string]OpCounts{}}
	for _, c := range txn.Sections {
		if !watchedRebuild(rebuild, c.Schema, schema, c.Table) {
			continue
		}
		counts := out.Tables[c.Table]
		switch c.Op {
		case "insert":
			counts.Insert += c.Rows
		case "update":
			counts.Update += c.Rows
		case "delete":
			counts.Delete += c.Rows
		}
		out.Tables[c.Table] = counts
	}
	return out, len(out.Tables) > 0
}
