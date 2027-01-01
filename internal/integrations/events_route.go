package integrations

import (
	"context"
	"net/http"

	"github.com/supatype/server/internal/integrations/events"
)

// eventsRoute is POST /events/v1/{integration}: the signature is the only authentication, so it
// asks for nothing but a ready feature.
func (s *Service) eventsRoute() http.HandlerFunc {
	inner := events.Handler(s.Set, s.eventStore, s.deps.Secrets, s.deps.Connected, events.WithClock(s.deps.Now), events.WithHeldSecret(s.heldEventSecret))
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.admit(w) {
			return
		}
		inner.ServeHTTP(w, r)
	}
}

// heldEventSecret is the signing secret kept with a pasted connection.
func (s *Service) heldEventSecret(ctx context.Context, integration string) (string, bool, error) {
	m := s.Connections()
	if m == nil {
		return "", false, nil
	}
	return m.EventSecret(ctx, integration)
}

// Has says whether a tenant has a stored connection for an integration that was not removed (a
// connection waiting on a new sign-in still counts). It is the Connected the events route asks
// before it accepts a tenant the signature does not cover. The manager is built when the feature
// becomes ready, so until then no tenant is known.
func (s *Service) Has(ctx context.Context, integration, tenant string) (bool, error) {
	m := s.Connections()
	if m == nil {
		return false, nil
	}
	return m.Has(ctx, integration, tenant)
}

// eventStore is the open store. Handlers only run when the service is ready, which is after the
// store is set.
func (s *Service) eventStore() events.Inserter {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store
}
