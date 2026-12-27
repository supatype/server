package schedules

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/supatype/server/internal/utilities"
)

// Handler is the admin API of the timed jobs, mounted at /admin/v1/schedules:
//
//	GET  /            the jobs with each one's next run and last result
//	GET  /{name}/runs one page of a job's stored history
//	POST /{name}/run  runs one job now and answers with its result
//
// It checks no credential. The gateway wraps it in the service-role check, as it does the functions
// admin API, because Studio reaches both through the same proxy.
func (s *Service) Handler() http.Handler {
	r := chi.NewRouter()
	r.Get("/", s.serveList)
	r.Get("/{name}/runs", s.serveRuns)
	r.Post("/{name}/run", s.serveRun)
	return r
}

func (s *Service) serveList(w http.ResponseWriter, _ *http.Request) {
	utilities.WriteJSON(w, http.StatusOK, s.Listing())
}

// serveRuns answers one page of a job's stored runs, newest first. limit defaults to 50 and is
// capped at 200; before is the id of the last run on the previous page.
func (s *Service) serveRuns(w http.ResponseWriter, r *http.Request) {
	limit := boundedLimit(intQuery(r, "limit", 50))
	before := int64(intQuery(r, "before", 0))
	runs, err := s.Runs(r.Context(), jobParam(r), limit, before)
	switch {
	case errors.Is(err, ErrHistoryOff):
		utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
	case err != nil:
		utilities.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not read job run history"})
	default:
		utilities.WriteJSON(w, http.StatusOK, map[string]any{"runs": runs})
	}
}

// jobParam is the job name in the path, decoded. The router matches the encoded path when a client
// escaped a character that needs none, as Studio does the colon of queue:<q>.
func jobParam(r *http.Request) string {
	raw := chi.URLParam(r, "name")
	if name, err := url.PathUnescape(raw); err == nil {
		return name
	}
	return raw
}

// intQuery reads a non-negative integer query parameter, returning fallback when absent or invalid.
func intQuery(r *http.Request, name string, fallback int) int {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return fallback
	}
	return v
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
