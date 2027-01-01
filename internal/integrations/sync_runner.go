package integrations

import (
	"context"
	"time"

	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/store"
	eventsync "github.com/supatype/server/internal/integrations/sync"
)

// DefaultSyncEvery is how often the leader looks for first copies that are due.
const DefaultSyncEvery = time.Minute

// syncWorker is what the sync ticker calls. eventsync.Runner is the real one.
type syncWorker interface {
	Tick(ctx context.Context) (bool, error)
}

// buildSyncer makes the first copy runner over the open store. Its pages are fetched through the
// pacing client, so the tenant's key and budget apply to every call.
func (s *Service) buildSyncer(st *store.Store, pacer *pacing.Client) *eventsync.Runner {
	return eventsync.NewRunner(eventsync.RunnerConfig{
		Store:    st,
		Phases:   st,
		CatchUps: st,
		Hooks:    s.deps.LongHooks,
		DB:       st.Pool(),
		Set:      s.Set,
		Caller:   pacer,
		Values:   st,
		Schema:   s.deps.Schema,
		Now:      s.deps.Now,
		Log:      s.log,
	})
}

// syncLoop runs the first copies on a ticker until ctx ends.
func (s *Service) syncLoop(ctx context.Context) {
	t := time.NewTicker(s.deps.SyncEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.syncTick(ctx)
		}
	}
}

// syncTick is one pass of the first copy runner. It does nothing while the feature is not ready, and
// only the replica holding the leader lock copies anything. A failure is logged as a fact.
func (s *Service) syncTick(ctx context.Context) {
	s.mu.Lock()
	w, state := s.syncer, s.state
	s.mu.Unlock()
	if state != Ready || w == nil {
		return
	}
	if _, err := w.Tick(ctx); err != nil && ctx.Err() == nil {
		s.log.WithError(err).Error("first copy pass failed")
	}
}
