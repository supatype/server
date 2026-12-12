package integrations

import (
	"net/http"

	"github.com/supatype/server/internal/integrations/erasure"
)

// erasureRoute serves the two erasure routes. It answers 503 while the feature is off, then hands
// the request to the erasure handler, which checks the service role.
func (s *Service) erasureRoute(w http.ResponseWriter, r *http.Request) {
	if !s.admit(w) {
		return
	}
	erasure.Handler(s.Eraser(), s.serviceKey).ServeHTTP(w, r)
}

// Eraser is the erasure engine on the service's database and the manifest being served. It is built
// per call, cheaply, so it always follows the current manifest and store. Before the database is
// open its calls answer erasure.ErrUnavailable.
//
// The event processor calls HandleTopic on it for an integration's erasure topics.
func (s *Service) Eraser() *erasure.Eraser {
	s.mu.Lock()
	st := s.store
	s.mu.Unlock()
	if st == nil {
		return erasure.New(nil, s.Set, s.deps.Schema)
	}
	return erasure.New(st.Pool(), s.Set, s.deps.Schema)
}
