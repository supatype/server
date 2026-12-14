package integrations

import (
	"context"
	"net/http"
	"time"

	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
	eventsync "github.com/supatype/server/internal/integrations/sync"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/utilities"
)

// buildWorker makes the event processor over the open store. The eraser is looked up per call, so
// it follows the manifest being served.
func (s *Service) buildWorker(st *store.Store, pacer *pacing.Client) eventWorker {
	return eventsync.NewProcessor(eventsync.Config{
		Store:  st,
		DB:     st.Pool(),
		Set:    s.Set,
		Caller: pacer,
		Eraser: lazyEraser{s},
		Hooks:  s.deps.Hooks,
		Values: st,
		Schema: s.deps.Schema,
		Now:    s.deps.Now,
		Log:    s.log,
	})
}

// lazyEraser asks the service for its current eraser on every topic.
type lazyEraser struct{ s *Service }

func (l lazyEraser) HandleTopic(ctx context.Context, integration string, rule spec.ErasureRule, tenant string, body any) error {
	return l.s.Eraser().HandleTopic(ctx, integration, rule, tenant, body)
}

// eventLoop drains the events table on a one second ticker, and on the same loop asks for the
// retention pass now and then. Both do nothing while the feature is not ready.
func (s *Service) eventLoop(ctx context.Context) {
	tick := time.NewTicker(s.deps.EventEvery)
	defer tick.Stop()
	purge := time.NewTicker(s.deps.PurgeEvery)
	defer purge.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.eventTick(ctx)
		case <-purge.C:
			s.purgeTick(ctx)
		}
	}
}

// readyWorker is the worker, or nil while the feature is not ready.
func (s *Service) readyWorker() eventWorker {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != Ready {
		return nil
	}
	return s.worker
}

// eventTick processes batches until one comes back short, so a backlog drains without waiting a
// second per batch. Failures are logged as a fact; the cause carries no event body.
func (s *Service) eventTick(ctx context.Context) {
	w := s.readyWorker()
	if w == nil {
		return
	}
	for {
		n, err := w.RunOnce(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.log.WithError(err).Error("event worker pass failed")
			}
			return
		}
		if n < eventsync.DefaultBatch || ctx.Err() != nil {
			return
		}
	}
}

// purgeTick deletes events past their retention when this replica is the leader.
func (s *Service) purgeTick(ctx context.Context) {
	w := s.readyWorker()
	if w == nil {
		return
	}
	n, _, err := w.Purge(ctx, s.deps.EventRetention, s.deps.FailedEventRetention)
	if err != nil && ctx.Err() == nil {
		s.log.WithError(err).Error("event retention pass failed")
		return
	}
	if n > 0 {
		s.log.WithField("deleted", n).Info("old events deleted")
	}
}

// replay serves the replay route once the feature is ready.
func (s *Service) replay(w http.ResponseWriter, r *http.Request) {
	if !s.admit(w) {
		return
	}
	if !modes.ServiceRoleBearer(r, s.serviceKey()) {
		utilities.WriteCodeMessage(w, http.StatusUnauthorized, "service_role_required", "this route needs the service role key")
		return
	}
	s.mu.Lock()
	st := s.store
	s.mu.Unlock()
	if st == nil {
		utilities.WriteCodeMessage(w, http.StatusServiceUnavailable, "integrations_unavailable", "integrations are not available on this server")
		return
	}
	eventsync.ReplayHandler(st, s.serviceKey).ServeHTTP(w, r)
}
