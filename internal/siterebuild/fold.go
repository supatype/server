package siterebuild

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/proxy"
)

// ParseLSN reads a Postgres LSN such as 0/16B3748 as a number, so two can be compared.
func ParseLSN(lsn string) (uint64, error) {
	hi, lo, ok := strings.Cut(strings.TrimSpace(lsn), "/")
	if !ok {
		return 0, fmt.Errorf("%q is not an LSN", lsn)
	}
	h, err := strconv.ParseUint(hi, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("%q is not an LSN", lsn)
	}
	l, err := strconv.ParseUint(lo, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("%q is not an LSN", lsn)
	}
	return h<<32 | l, nil
}

// delta is what a batch adds to the pending row.
type delta struct {
	changes map[string]changelog.OpCounts
	sites   proxy.SiteSelector
	through string
	touched []string
}

func (d *delta) empty() bool { return len(d.changes) == 0 }

// plan reduces the transactions past folded to a delta, using the manifest's table map. A transaction
// at or before folded is one a re-read batch already counted.
func plan(txns []changelog.FoldTxn, watched map[string]proxy.TableSiteRebuild, folded uint64) (delta, error) {
	d := delta{changes: map[string]changelog.OpCounts{}}
	high := folded
	for _, txn := range txns {
		lsn, err := ParseLSN(txn.CommitLSN)
		if err != nil {
			return d, err
		}
		if lsn <= folded {
			continue
		}
		if lsn > high {
			high, d.through = lsn, txn.CommitLSN
		}
		d.add(txn, watched)
	}
	return d, nil
}

func (d *delta) add(txn changelog.FoldTxn, watched map[string]proxy.TableSiteRebuild) {
	for table, counts := range txn.Tables {
		entry, ok := watched[table]
		if !ok {
			continue
		}
		sum := d.changes[entry.Model]
		sum.Insert += counts.Insert
		sum.Update += counts.Update
		sum.Delete += counts.Delete
		d.changes[entry.Model] = sum
		d.sites = unionSites(d.sites, entry.Sites, len(d.touched) == 0)
		d.touched = append(d.touched, table)
	}
}

// unionSites folds a table's sites into the running selection; the first table sets it.
func unionSites(have, add proxy.SiteSelector, first bool) proxy.SiteSelector {
	if first {
		return add
	}
	return have.Union(add)
}

// addCounts sums two change maps.
func addCounts(into, add map[string]changelog.OpCounts) map[string]changelog.OpCounts {
	if into == nil {
		into = map[string]changelog.OpCounts{}
	}
	for model, c := range add {
		sum := into[model]
		sum.Insert += c.Insert
		sum.Update += c.Update
		sum.Delete += c.Delete
		into[model] = sum
	}
	return into
}

// Fold counts a batch into the pending row, opening one if none exists, and moves the fold position
// past it, all in one transaction. A batch read twice is counted once. It returns the tables it
// counted, so the caller can see whether a visibleAt table changed.
func (s *Store) Fold(ctx context.Context, txns []changelog.FoldTxn, watched map[string]proxy.TableSiteRebuild, now time.Time) ([]string, error) {
	var touched []string
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if err := ensureState(ctx, tx); err != nil {
			return err
		}
		folded, err := lockFolded(ctx, tx)
		if err != nil {
			return err
		}
		d, err := plan(txns, watched, folded)
		if err != nil || d.through == "" {
			return err
		}
		touched = d.touched
		if err := applyDelta(ctx, tx, d, now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `update `+stateTbl+` set folded_through_lsn = $1::pg_lsn, updated_at = now() where id`, d.through)
		return err
	})
	return touched, err
}

// lockFolded locks the state row and reads the fold position, zero when nothing was folded yet.
func lockFolded(ctx context.Context, tx pgx.Tx) (uint64, error) {
	var lsn *string
	if err := tx.QueryRow(ctx, `select folded_through_lsn::text from `+stateTbl+` where id for update`).Scan(&lsn); err != nil {
		return 0, err
	}
	if lsn == nil {
		return 0, nil
	}
	return ParseLSN(*lsn)
}

func applyDelta(ctx context.Context, tx pgx.Tx, d delta, now time.Time) error {
	if d.empty() {
		return nil
	}
	row, err := openPending(ctx, tx, ReasonChanges, now)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `update `+rebuilds+` set changes = $2, sites = $3, last_change_at = $4 where id = $1::uuid`,
		row.ID, addCounts(row.Changes, d.changes), mergeSites(row, d.sites), now)
	return err
}

// mergeSites is the sites a pending row rebuilds once a delta joins it. A row that has no changes yet
// takes the delta's.
func mergeSites(row *Row, add proxy.SiteSelector) proxy.SiteSelector {
	if len(row.Changes) == 0 && row.Scheduled == 0 && !row.Manual {
		return add
	}
	return row.Sites.Union(add)
}

// afterPendingInsert runs between the insert and the re-check, so a test can move the pending row on
// at the moment a real replica would.
var afterPendingInsert func()

// openPending makes sure one pending row exists and returns it locked. Folds, the scheduled moment
// and a manual request on different replicas all land on the same row, because the partial unique
// index allows only one. The sender may move that row on to sending between the insert, which found
// it and did nothing, and the lock; the insert is then tried once more and opens the next row.
func openPending(ctx context.Context, tx pgx.Tx, reason string, now time.Time) (*Row, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := tx.Exec(ctx, `insert into `+rebuilds+` (reason, first_change_at, last_change_at) values ($1, $2, $2)
		on conflict ((true)) where status = 'pending' do nothing`, reason, now); err != nil {
			return nil, err
		}
		if afterPendingInsert != nil {
			afterPendingInsert()
		}
		row, err := one(ctx, tx, `status = 'pending' for update`)
		if err != nil || row != nil {
			return row, err
		}
	}
	return nil, ErrNotFound
}

// FoldScheduled counts one visibleAt moment into the pending row, opening one if none exists. It goes
// through the same debounce: the row's last change is now.
func (s *Store) FoldScheduled(ctx context.Context, now time.Time) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		row, err := openPending(ctx, tx, ReasonScheduled, now)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `update `+rebuilds+` set scheduled_hits = scheduled_hits + 1, last_change_at = $2 where id = $1::uuid`, row.ID, now)
		return err
	})
}

// RequestManual makes the pending row fire without waiting for quiet, opening one if none exists, and
// resumes a paused trigger. who is a Studio user id or "cli".
func (s *Store) RequestManual(ctx context.Context, who string, now time.Time) (*Row, error) {
	var id string
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		row, err := openPending(ctx, tx, ReasonManual, now)
		if err != nil {
			return err
		}
		id = row.ID
		if _, err = tx.Exec(ctx, `update `+rebuilds+` set manual = true, requested_by = $2 where id = $1::uuid`, id, who); err != nil {
			return err
		}
		return ensureThen(ctx, tx, `paused_at = null, paused_target = null, consecutive_failures = 0`)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}
