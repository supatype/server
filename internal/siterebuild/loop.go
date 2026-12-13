package siterebuild

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
)

// Step is one pass of the leader: follow the next visibleAt, expire sends that never deployed, and
// either continue the row being sent or decide whether the pending one fires. Run calls it every tick.
func (s *Service) Step(ctx context.Context) {
	st, _ := s.ready()
	if st == nil || !s.lead(ctx) {
		return
	}
	now := s.now()
	s.followTarget(ctx, st)
	s.followVisible(ctx, st, now)
	if err := st.ExpireNoDeploy(ctx, now); err != nil {
		s.log.WithError(err).Warn("could not expire rebuilds that never deployed")
	}
	if s.continueSending(ctx, st, now) {
		return
	}
	s.maybeFire(ctx, st, now)
}

// followTarget resumes a paused trigger when a push changed the target since it paused. The hash the
// trigger paused against is in the database, so this holds across restarts and replicas.
func (s *Service) followTarget(ctx context.Context, st *Store) {
	state, err := st.LoadState(ctx)
	if err != nil || state.PausedAt == nil || state.PausedTarget == nil || *state.PausedTarget == s.targetHash() {
		return
	}
	if err := st.ClearPaused(ctx); err != nil {
		s.log.WithError(err).Warn("could not resume after the target changed")
	}
}

// targetHash identifies the target being served: its kind, address and secret names, never a value.
func (s *Service) targetHash() string {
	t := s.manifest().SiteRebuildTarget
	if t == nil {
		return hashOf("none")
	}
	return hashOf(fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s", t.Kind, t.Repo, t.Event, t.URL, envName(t.URLEnv), envName(t.Token), envName(t.Secret)))
}

func envName(ref *proxy.EnvRef) string {
	if ref == nil {
		return ""
	}
	return ref.Env
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// followVisible keeps next_visible_at current and folds a scheduled moment once it arrives (D8).
func (s *Service) followVisible(ctx context.Context, st *Store, now time.Time) {
	if s.visibleDirty.Swap(false) || s.lastVisible.IsZero() || now.Sub(s.lastVisible) >= RecheckEvery {
		s.readNextVisible(ctx, st, now)
	}
	if s.nextVisible == nil || now.Before(*s.nextVisible) {
		return
	}
	if err := st.FoldScheduled(ctx, now); err != nil {
		s.log.WithError(err).Warn("could not fold a scheduled rebuild")
		return
	}
	s.nextVisible = nil
	s.visibleDirty.Store(true)
}

func (s *Service) readNextVisible(ctx context.Context, st *Store, now time.Time) {
	at, err := st.NextVisible(ctx, s.schema(), s.manifest().SiteRebuild)
	if err != nil {
		s.log.WithError(err).Warn("could not read the next time a row becomes visible")
		return
	}
	s.lastVisible, s.nextVisible = now, at
	if err := st.SetNextVisible(ctx, at); err != nil {
		s.log.WithError(err).Warn("could not record the next time a row becomes visible")
	}
}

// continueSending carries on a row that is being sent: its next retry when it is due, or the resend
// after a restart. It reports whether a row is in flight, so nothing else fires.
func (s *Service) continueSending(ctx context.Context, st *Store, now time.Time) bool {
	row, err := st.Sending(ctx)
	if err != nil {
		s.log.WithError(err).Warn("could not look for a rebuild being sent")
		return true
	}
	if row == nil {
		return false
	}
	switch {
	case row.NextAttemptAt == nil:
		// Nothing records a result without clearing this, so the row was left by a process that died.
		row.Attempts++
		if err := st.CountResend(ctx, row.ID); err != nil {
			s.log.WithError(err).Warn("could not count a resend")
			return true
		}
	case now.Before(*row.NextAttemptAt):
		return true
	}
	s.attempt(ctx, st, row, now)
	return true
}

// maybeFire sends the pending row when Decide says so, or records that the limit holds it.
func (s *Service) maybeFire(ctx context.Context, st *Store, now time.Time) {
	facts, err := s.facts(ctx, st, now)
	if err != nil || facts.Pending == nil || s.manifest().SiteRebuildTarget == nil {
		if err != nil {
			s.log.WithError(err).Warn("could not read what the rebuild decision needs")
		}
		return
	}
	switch d := Decide(facts); d.Action {
	case Hold:
		if facts.Pending.HeldUntil == nil || !facts.Pending.HeldUntil.Equal(d.HeldUntil) {
			_ = st.Hold(ctx, facts.Pending.ID, d.HeldUntil)
		}
	case Fire:
		s.fire(ctx, st, facts.Pending, now)
	}
}

func (s *Service) facts(ctx context.Context, st *Store, now time.Time) (Facts, error) {
	f := Facts{Now: now, Limit: s.manifest().Limits.SiteRebuildLimit()}
	var err error
	if f.Pending, err = st.Pending(ctx); err != nil || f.Pending == nil {
		return f, err
	}
	sending, err := st.Sending(ctx)
	if err != nil {
		return f, err
	}
	f.Sending = sending != nil
	state, err := st.LoadState(ctx)
	if err != nil {
		return f, err
	}
	f.Paused = state.PausedAt != nil
	f.SentInWindow, f.OldestInWindow, err = st.SentWindow(ctx, now.Add(-Window))
	return f, err
}

func (s *Service) fire(ctx context.Context, st *Store, row *Row, now time.Time) {
	if err := st.StartSending(ctx, row.ID); err != nil {
		s.log.WithError(err).Warn("could not start sending a rebuild")
		return
	}
	row.Attempts = 1
	s.attempt(ctx, st, row, now)
}

// attempt makes one attempt on a row and records how it went.
func (s *Service) attempt(ctx context.Context, st *Store, row *Row, now time.Time) {
	body, err := PayloadFor(row, s.deps.Project, s.deps.Environment)
	res := outbound.Result{Outcome: outbound.Final, Reason: "the request could not be built"}
	if err == nil {
		res = s.deps.Sender.Send(ctx, outbound.Delivery{ID: row.ID, Attempt: row.Attempts, Body: body})
	}
	s.record(ctx, st, row, res, now)
}

// record applies an attempt's result: sent, a retry scheduled, or failed.
func (s *Service) record(ctx context.Context, st *Store, row *Row, res outbound.Result, now time.Time) {
	var err error
	switch res.Outcome {
	case outbound.Delivered:
		if err = st.RecordSent(ctx, row.ID, res.Status, now); err == nil {
			err = st.Prune(ctx)
		}
	case outbound.Retry:
		if wait, ok := RetryWait(row.Attempts, res.RetryAfter); ok {
			err = st.RecordRetry(ctx, row.ID, now.Add(wait), res.Status, res.Reason)
			break
		}
		err = s.fail(ctx, st, row, res, now)
	default:
		err = s.fail(ctx, st, row, res, now)
	}
	if err != nil {
		s.log.WithError(err).WithField("rebuild", row.ID).Warn("could not record how a rebuild went")
	}
}

func (s *Service) fail(ctx context.Context, st *Store, row *Row, res outbound.Result, now time.Time) error {
	paused, err := st.RecordFailed(ctx, row.ID, res.Status, res.Reason, s.targetHash(), now)
	if err == nil && paused {
		s.log.Warn("content rebuilds are paused after repeated failures; fix the target and press Rebuild now or resume")
	}
	return err
}
