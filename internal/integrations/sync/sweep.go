package sync

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// forgetTimeout bounds the cleanup of a finished or failed sweep's seen ids.
const forgetTimeout = 10 * time.Second

// sweepRow is one weekly pass for a tenant's model: it reads every record id the outside service
// holds, records them in sweep_seen, and only when it read every page deletes the local rows (and
// their children) whose id was not seen, each one only after the service itself says it is gone
// (decision 32, see confirm). A pass that stopped on the way, for any reason, deletes nothing. A list
// with no record at all is taken as a fault of the call, not as an empty account, and deletes nothing
// either.
func (r *Runner) sweepRow(ctx context.Context, row store.SyncRow) (passResult, error) {
	src, lst, err := r.listing(row)
	if err != nil {
		return passResult{}, err
	}
	runID, err := r.cfg.Phases.StartSweep(ctx, row.SyncKey)
	if err != nil {
		return passResult{}, err
	}
	defer r.forget(ctx, runID)
	seen := 0
	pages, err := r.walk(ctx, row, lst, "", pageSink{
		take: func(ctx context.Context, page graphPage) error {
			n, err := r.recordSeen(ctx, src, runID, page.items)
			seen += n
			return err
		},
		advance: func(ctx context.Context, _ string) error { return r.cfg.Phases.TouchSync(ctx, row.SyncKey) },
	})
	res := passResult{pages: pages}
	// Decision 33: a listing that returned no ids at all deletes nothing. An empty answer is more
	// likely a fault of the call than an empty account. Events still remove rows one by one.
	if err != nil || seen == 0 {
		return res, err
	}
	res.rows, err = r.deleteUnseen(ctx, row, src, runID)
	return res, err
}

// forget clears a run's seen ids, also when the server is shutting down. A failure is left for the
// next sweep of the same row, which clears what it finds.
func (r *Runner) forget(ctx context.Context, runID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forgetTimeout)
	defer cancel()
	if err := r.cfg.Phases.ClearSweepSeen(ctx, runID); err != nil {
		r.cfg.Log.WithError(err).Warn("a sweep's seen ids could not be cleared")
	}
}

// recordSeen stores the ids of one page and says how many there were. A record with no id means the
// sweep cannot tell what the service holds, which no retry cures.
func (r *Runner) recordSeen(ctx context.Context, src spec.Source, runID string, items []any) (int, error) {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		id, ok := spec.Get(item, src.ID)
		if !ok || id == nil {
			return 0, permanent(errNoID)
		}
		ids = append(ids, rowText(scalar(id)))
	}
	if len(ids) == 0 {
		return 0, nil
	}
	return len(ids), r.cfg.Phases.AddSweepSeen(ctx, runID, ids)
}

// deleteUnseen walks the tenant's local ids in order, a batch at a time, and removes those the run
// did not see. It reports how many parent rows went.
func (r *Runner) deleteUnseen(ctx context.Context, row store.SyncRow, src spec.Source, runID string) (int, error) {
	deleted, after := 0, ""
	for {
		n, last, err := r.sweepBatch(ctx, row, src, runID, after)
		deleted += n
		if err != nil || last == "" {
			return deleted, err
		}
		after = last
	}
}

// sweepBatch settles the unseen rows among the next batch of local ids. It reads the batch, asks the
// service about each unseen row, and then, in one transaction as the service role, deletes the rows
// the service says are gone and saves the ones it says still exist. It returns how many parent rows
// went and the last id it looked at, or "" when there are no more.
func (r *Runner) sweepBatch(ctx context.Context, row store.SyncRow, src spec.Source, runID, after string) (int, string, error) {
	ids, unseen, err := r.readBatch(ctx, row, src, runID, after)
	if err != nil || len(ids) == 0 {
		return 0, "", err
	}
	v, err := r.confirm(ctx, row, src, unseen)
	if err != nil {
		return 0, "", err
	}
	removed, err := r.applyVerdict(ctx, row, src, v)
	if err != nil {
		return 0, "", err
	}
	if len(ids) < sweepBatch {
		return removed, "", nil
	}
	return removed, ids[len(ids)-1], nil
}

// readBatch reads the next batch of the tenant's local ids and says which of them the run did not
// see. It holds its connection only for the read, so the calls that follow do not hold one.
func (r *Runner) readBatch(ctx context.Context, row store.SyncRow, src spec.Source, runID, after string) ([]string, []string, error) {
	tx, err := r.cfg.DB.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE service_role"); err != nil {
		return nil, nil, err
	}
	ids, err := localIDs(ctx, tx, Target{Schema: r.cfg.Schema, Table: row.Table}, src, row.Tenant, after)
	if err != nil || len(ids) == 0 {
		return nil, nil, dbFailure(err)
	}
	unseen, err := r.cfg.Phases.SweepUnseen(ctx, runID, ids)
	return ids, unseen, err
}

// verdict is what the service said about the rows a listing did not show: the ids it says are gone,
// and the records it says still exist.
type verdict struct {
	gone []string
	live []any
}

// confirm asks the service about each row the listing did not show, through the refetch path of an
// unsigned remove and the pacing client (decision 32). A row is deleted only when the service says it
// is gone. A record that still exists is saved instead. A refetch that fails settles nothing for its
// row: the row is kept, the failure is logged without the row's id, and the next sweep asks again.
func (r *Runner) confirm(ctx context.Context, row store.SyncRow, src spec.Source, unseen []string) (verdict, error) {
	var v verdict
	for _, id := range unseen {
		rf, err := refetchRecord(ctx, r.cfg.Caller, row.Integration, row.Tenant, src, id)
		switch {
		case ctx.Err() != nil:
			return verdict{}, ctx.Err()
		case err != nil:
			r.cfg.Log.WithFields(logrus.Fields{"integration": row.Integration, "tenant": row.Tenant, "table": row.Table}).
				WithError(err).Warn("a row missing from the listing could not be confirmed with the service, so it was kept")
		case rf.gone:
			v.gone = append(v.gone, id)
		default:
			v.live = append(v.live, rf.object)
		}
	}
	return v, nil
}

// applyVerdict deletes the confirmed rows and saves the ones that still exist, in one transaction as
// the service role, and reports how many parent rows went. It opens nothing when there is nothing to do.
func (r *Runner) applyVerdict(ctx context.Context, row store.SyncRow, src spec.Source, v verdict) (int, error) {
	if len(v.gone) == 0 && len(v.live) == 0 {
		return 0, nil
	}
	var session map[string]any
	if len(v.live) > 0 {
		var err error
		if session, err = loadSession(ctx, r.cfg.Values, src, row.Tenant); err != nil {
			return 0, err
		}
	}
	tx, err := r.cfg.DB.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE service_role"); err != nil {
		return 0, err
	}
	removed, err := writeVerdict(ctx, tx, Target{Schema: r.cfg.Schema, Table: row.Table}, src, Incoming{Tenant: row.Tenant, Session: session}, v)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return removed, nil
}

// writeVerdict deletes the confirmed rows and saves the live ones inside tx. base carries the tenant
// and its session values.
func writeVerdict(ctx context.Context, tx pgx.Tx, target Target, src spec.Source, base Incoming, v verdict) (int, error) {
	removed, err := removeRows(ctx, tx, target, src, base.Tenant, v.gone)
	if err != nil {
		return 0, err
	}
	return removed, saveLive(ctx, tx, target, src, base, v.live)
}

func removeRows(ctx context.Context, tx pgx.Tx, target Target, src spec.Source, tenant string, ids []string) (int, error) {
	removed := 0
	for _, id := range ids {
		n, err := Remove(ctx, tx, target, src, tenant, id)
		if err != nil {
			return 0, dbFailure(err)
		}
		removed += int(n)
	}
	return removed, nil
}

// saveLive applies the records a refetch returned, read the way a refetched record is read.
func saveLive(ctx context.Context, tx pgx.Tx, target Target, src spec.Source, base Incoming, objects []any) error {
	if len(objects) == 0 {
		return nil
	}
	shaped := shapedSource(src)
	for _, obj := range objects {
		if err := applyNode(ctx, tx, target, shaped, base, obj); err != nil {
			return nodeFailure(err)
		}
	}
	return nil
}

// localIDs reads the next batch of the tenant's ids, as text, after the given one. A model with no
// tenant column is all one tenant's.
func localIDs(ctx context.Context, tx pgx.Tx, target Target, src spec.Source, tenant, after string) ([]string, error) {
	id := pgx.Identifier{src.Columns.ID}.Sanitize()
	where, args := " WHERE "+id+"::text > $1", []any{after, sweepBatch}
	if src.Columns.Tenant != "" {
		where += " AND " + pgx.Identifier{src.Columns.Tenant}.Sanitize() + " = $3"
		args = append(args, tenant)
	}
	// Every name below went through pgx.Identifier.Sanitize and every value is a parameter.
	rows, err := tx.Query(ctx, "SELECT "+id+"::text FROM "+target.ident()+where+" ORDER BY "+id+"::text LIMIT $2", args...)
	if err != nil {
		return nil, fmt.Errorf("list local ids: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("read local id: %w", err)
		}
		ids = append(ids, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list local ids: %w", err)
	}
	return ids, nil
}
