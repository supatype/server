package sync

import (
	"context"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

const (
	// DefaultChangesEvery is how long a tenant's model waits between two nightly changes runs.
	DefaultChangesEvery = 24 * time.Hour
	// DefaultSweepEvery is how long it waits between two sweeps.
	DefaultSweepEvery = 7 * 24 * time.Hour
	// changesLookback is how far before its schedule time the first changes run reaches, so a record
	// updated while the first copy was running is not missed. The version guard makes a record read
	// twice harmless.
	changesLookback = 24 * time.Hour
	// sweepBatch is how many local ids a sweep checks against the seen ids at a time.
	sweepBatch = 1000
)

// PhaseStore is the periodic part of the sync_state table and the seen ids of a sweep, as the runner
// uses them. *store.Store is the real one.
type PhaseStore interface {
	ClaimPhases(ctx context.Context, phases []string, limit int, lease time.Duration) ([]store.SyncRow, error)
	ScheduleFollowUp(ctx context.Context, integration, table, phase string, due time.Time, cursor string) error
	CompletePhase(ctx context.Context, k store.SyncKey, next time.Time, cursor string) error
	TouchSync(ctx context.Context, k store.SyncKey) error
	StartSweep(ctx context.Context, k store.SyncKey) (string, error)
	AddSweepSeen(ctx context.Context, runID string, ids []string) error
	SweepUnseen(ctx context.Context, runID string, ids []string) ([]string, error)
	ClearSweepSeen(ctx context.Context, runID string) error
}

// followUp is a periodic run a model is due to get once its first copy is done.
type followUp struct {
	phase  string
	due    time.Time
	cursor string
}

// schedule makes the nightly changes and the weekly sweep exist for every tenant whose first copy is
// done. A row that already exists keeps its own clock, so this only adds rows: for a model that has
// just gained a changes block, or a tenant whose first copy just ended. A failure is logged and the
// next pass tries again.
func (r *Runner) schedule(ctx context.Context) {
	if r.cfg.Phases == nil {
		return
	}
	for table, src := range r.cfg.Set().Sources {
		for _, f := range r.followUps(src) {
			if err := r.cfg.Phases.ScheduleFollowUp(ctx, src.Integration, table, f.phase, f.due, f.cursor); err != nil && ctx.Err() == nil {
				r.cfg.Log.WithFields(logrus.Fields{"integration": src.Integration, "model": table, "phase": f.phase, "status": "unrecorded"}).
					Error("a periodic sync could not be scheduled")
			}
		}
	}
}

// followUps lists the periodic runs a source gets. A style or page style that is not built is logged
// once and left out.
func (r *Runner) followUps(src spec.Source) []followUp {
	now := r.cfg.Now()
	var out []followUp
	if ch := src.Changes; ch != nil && r.built(src.Integration, ch.Style, spec.ChangesUpdatedSince) &&
		r.builtListing(src.Integration, store.PhaseChanges, ch.Page.Style) {
		since := now.Add(-changesLookback).UTC().Format(time.RFC3339)
		out = append(out, followUp{store.PhaseChanges, now.Add(r.cfg.ChangesEvery), since})
	}
	if fc := src.FirstCopy; fc != nil && r.builtListing(src.Integration, store.PhaseSweep, fc.Page.Style) {
		out = append(out, followUp{store.PhaseSweep, now.Add(r.cfg.SweepEvery), ""})
	}
	return out
}

// builtListing says whether this server runs a listing page style for a phase, logging once when it
// does not.
func (r *Runner) builtListing(integration, phase, style string) bool {
	if listingPageBuilt(phase, style) {
		return true
	}
	return r.built(integration, style, spec.PageGraphQLCursor)
}

// built says whether a style is the one this server builds. A style that is not is logged once per
// integration and style, not on every pass.
func (r *Runner) built(integration, style, want string) bool {
	if style == want {
		return true
	}
	if _, seen := r.warned.LoadOrStore(integration+"/"+style, true); !seen {
		r.cfg.Log.Infof("integration %s: %s is not available in this server", integration, style)
	}
	return false
}
