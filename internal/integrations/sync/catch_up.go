package sync

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// CatchUpStore is the catch-up part of the sync_state table. *store.Store is the real one.
type CatchUpStore interface {
	EnsureCatchUp(ctx context.Context, integration string) error
	RestartCatchUp(ctx context.Context, integration, tenant string) error
	SetupState(ctx context.Context, integration, tenant string) (json.RawMessage, error)
}

var (
	errNoCatchUp     = errors.New("the integration no longer has a catch-up")
	errCatchUpAnswer = errors.New("the catch-up hook gave an answer that cannot be used")
)

// catchUpRequest is what a catch-up hook receives for one page. Cursor is what it last answered:
// empty on the very first call, and after that either the next page or where the last run ended. Events
// are the topics the project listens to now, which a push may have changed since the key was
// connected. State is what the setup hook asked to have kept.
type catchUpRequest struct {
	Integration string          `json:"integration"`
	Cursor      string          `json:"cursor"`
	Events      []string        `json:"events,omitempty"`
	State       json.RawMessage `json:"state,omitempty"`
}

// catchUpAnswer is the hook's answer. Done says this run has read everything, and the cursor is then
// kept for the start of the next run.
type catchUpAnswer struct {
	Cursor string `json:"cursor"`
	Done   bool   `json:"done"`
}

func catchUpOf(set *spec.Set, integration string) *spec.CatchUp {
	it, ok := set.Integration(integration)
	if !ok || it.Connection == nil {
		return nil
	}
	return it.Connection.CatchUp
}

// startCatchUp makes a connection's catch-up read everything from the start, as a key that was just
// saved may belong to another account than the one before it.
func (r *Runner) startCatchUp(ctx context.Context, integration, tenant string) {
	if r.cfg.CatchUps == nil || catchUpOf(r.cfg.Set(), integration) == nil {
		return
	}
	if err := r.cfg.CatchUps.RestartCatchUp(ctx, integration, tenant); err != nil {
		r.logUnscheduled(integration)
	}
}

// ensureCatchUps gives a connection a catch-up when a push adds one to an integration already
// connected. A failure is logged and the next pass tries again.
func (r *Runner) ensureCatchUps(ctx context.Context) {
	if r.cfg.CatchUps == nil {
		return
	}
	set := r.cfg.Set()
	for name := range set.Integrations {
		if catchUpOf(set, name) == nil {
			continue
		}
		if err := r.cfg.CatchUps.EnsureCatchUp(ctx, name); err != nil && ctx.Err() == nil {
			r.logUnscheduled(name)
		}
	}
}

func (r *Runner) logUnscheduled(integration string) {
	r.cfg.Log.WithFields(logrus.Fields{"integration": integration, "phase": store.PhaseCatchUp, "status": "unrecorded"}).
		Error("a catch-up could not be scheduled")
}

// catchUpRow runs the integration's catch-up from the connection's saved place.
func (r *Runner) catchUpRow(ctx context.Context, row store.SyncRow) (passResult, error) {
	res := passResult{mark: row.Cursor}
	declared := catchUpOf(r.cfg.Set(), row.Integration)
	if declared == nil {
		return res, permanent(errNoCatchUp)
	}
	if r.cfg.Hooks == nil {
		return res, errNoHooks
	}
	state, err := r.cfg.CatchUps.SetupState(ctx, row.Integration, row.Tenant)
	if err != nil {
		return res, err
	}
	req := catchUpRequest{Integration: row.Integration, Events: r.cfg.Set().Topics(row.Integration), State: state}
	return r.catchUpPages(ctx, row, declared.Handler, req)
}

// catchUpPages calls the catch-up hook until it says the run is done, saving its place after every
// call, so a run that is cut short carries on where it stopped.
func (r *Runner) catchUpPages(ctx context.Context, row store.SyncRow, handler string, req catchUpRequest) (passResult, error) {
	res := passResult{mark: row.Cursor}
	for {
		req.Cursor = res.mark
		answer, err := r.catchUpPage(ctx, handler, req)
		if err != nil {
			return res, err
		}
		res.pages++
		if answer.Done {
			res.mark = answer.Cursor
			return res, nil
		}
		if answer.Cursor == res.mark {
			return res, permanent(errCursorStuck)
		}
		res.mark = answer.Cursor
		if err := r.cfg.Store.SaveSyncProgress(ctx, row.SyncKey, res.mark); err != nil {
			return res, err
		}
	}
}

func (r *Runner) catchUpPage(ctx context.Context, handler string, req catchUpRequest) (catchUpAnswer, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return catchUpAnswer{}, err
	}
	said, err := r.cfg.Hooks.Call(ctx, handler, payload)
	var no *HookRefusal
	if errors.As(err, &no) && no.Message != "" {
		return catchUpAnswer{}, permanent(errors.New(no.Message))
	}
	if errors.Is(err, ErrHookRejected) {
		return catchUpAnswer{}, permanent(err)
	}
	if err != nil {
		return catchUpAnswer{}, err
	}
	var answer catchUpAnswer
	if json.Unmarshal(said.Rows, &answer) != nil {
		return catchUpAnswer{}, permanent(errCatchUpAnswer)
	}
	return answer, nil
}

// catchUpEvery is how long a connection waits between two runs.
func (r *Runner) catchUpEvery(integration string) time.Duration {
	if declared := catchUpOf(r.cfg.Set(), integration); declared != nil && declared.EverySeconds > 0 {
		return time.Duration(declared.EverySeconds) * time.Second
	}
	return DefaultChangesEvery
}

// giveUp ends a pass that failed for good or too often. A catch-up is tried again at its next turn,
// with the reason kept for Studio to show: one bad night must not stop it for ever. Any other sync
// stays failed until someone resets it.
func (r *Runner) giveUp(ctx context.Context, row store.SyncRow, reason string) error {
	if row.Phase != store.PhaseCatchUp {
		return r.cfg.Store.FailSync(ctx, row.SyncKey, reason)
	}
	return r.cfg.Store.DeferSync(ctx, row.SyncKey, r.cfg.Now().Add(r.catchUpEvery(row.Integration)), 0, reason)
}
