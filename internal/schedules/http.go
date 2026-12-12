package schedules

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/supatype/server/internal/utilities"
)

// Handler is the admin API of the timed jobs, mounted at /admin/v1/schedules:
//
//	GET  /           the jobs with each one's next run and last result
//	POST /{name}/run runs one job now and answers with its result
//
// It checks no credential. The gateway wraps it in the service-role check, as it does the functions
// admin API, because Studio reaches both through the same proxy.
func (s *Service) Handler() http.Handler {
	r := chi.NewRouter()
	r.Get("/", s.serveList)
	r.Post("/{name}/run", s.serveRun)
	return r
}

func (s *Service) serveList(w http.ResponseWriter, _ *http.Request) {
	utilities.WriteJSON(w, http.StatusOK, s.Listing())
}

// serveRun runs a job on this replica and answers with how the run came out. A run that failed is still a
// 200: the request did what it was asked, and the outcome says how the call went.
func (s *Service) serveRun(w http.ResponseWriter, r *http.Request) {
	res, err := s.RunNow(r.Context(), chi.URLParam(r, "name"))
	switch {
	case errors.Is(err, ErrNoSuchJob):
		utilities.WriteJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.Is(err, ErrOff):
		utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error(), "reason": s.deps.Off})
	default:
		utilities.WriteJSON(w, http.StatusOK, map[string]LastResult{"result": res})
	}
}
