package integrations

import (
	"net/http"

	eventsync "github.com/supatype/server/internal/integrations/sync"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/utilities"
)

// firstCopy serves POST /integrations/v1/first-copy once the feature is ready: it starts a tenant's
// first copy for an integration whose key is static (decision 28).
func (s *Service) firstCopy(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	sched := s.scheduler
	s.mu.Unlock()
	if !s.serviceRoleWhenReady(w, r, sched != nil) {
		return
	}
	eventsync.FirstCopyHandler(sched, s.Set, s.serviceKey).ServeHTTP(w, r)
}

// retryCopies serves POST /integrations/v1/first-copy/retry once the feature is ready: it puts
// failed first copies back to due (decision 29).
func (s *Service) retryCopies(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	st := s.store
	s.mu.Unlock()
	if !s.serviceRoleWhenReady(w, r, st != nil) {
		return
	}
	eventsync.RetryCopiesHandler(st, s.Set, s.serviceKey).ServeHTTP(w, r)
}

// serviceRoleWhenReady writes the 503 when the feature is off or the part the route needs is not
// built (have is false), and the 401 when the caller is not the service role. It reports whether the
// route may go on.
func (s *Service) serviceRoleWhenReady(w http.ResponseWriter, r *http.Request, have bool) bool {
	if !s.admit(w) {
		return false
	}
	if !modes.ServiceRoleBearer(r, s.serviceKey()) {
		utilities.WriteCodeMessage(w, http.StatusUnauthorized, "service_role_required", "this route needs the service role key")
		return false
	}
	if !have {
		utilities.WriteCodeMessage(w, http.StatusServiceUnavailable, "integrations_unavailable", "integrations are not available on this server")
		return false
	}
	return true
}
