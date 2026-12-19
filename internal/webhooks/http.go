package webhooks

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/supatype/server/internal/utilities"
)

// Handler is the admin API of schema-declared webhooks, mounted at /admin/v1/webhooks:
//
//	GET  /                                           the declared webhooks
//	GET  /{name}/deliveries                          one page of delivery history
//	POST /{name}/deliveries/{id}/resend              resend a delivery
//
// It checks no credential. The gateway wraps it in the service-role check, as it does the schedules
// admin API, because Studio reaches both through the same proxy.
func (s *Service) Handler() http.Handler {
	r := chi.NewRouter()
	r.Get("/", s.serveList)
	r.Get("/{name}/deliveries", s.serveDeliveries)
	r.Post("/{name}/deliveries/{id}/resend", s.serveResend)
	return r
}

func (s *Service) serveList(w http.ResponseWriter, _ *http.Request) {
	utilities.WriteJSON(w, http.StatusOK, s.Listing())
}

func (s *Service) serveDeliveries(w http.ResponseWriter, r *http.Request) {
	limit := intParam(r, "limit", 50)
	before := int64(intParam(r, "before", 0))
	deliveries, err := s.Deliveries(r.Context(), chi.URLParam(r, "name"), limit, before)
	switch {
	case errors.Is(err, ErrOff):
		utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
	case err != nil:
		utilities.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not read webhook deliveries"})
	default:
		utilities.WriteJSON(w, http.StatusOK, map[string]any{"deliveries": deliveries})
	}
}

func (s *Service) serveResend(w http.ResponseWriter, r *http.Request) {
	delivery, err := s.Resend(r.Context(), chi.URLParam(r, "name"), chi.URLParam(r, "id"))
	switch {
	case errors.Is(err, ErrOff):
		utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
	case errors.Is(err, ErrNotFound):
		utilities.WriteJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	case err != nil:
		utilities.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not resend the delivery"})
	default:
		utilities.WriteJSON(w, http.StatusOK, map[string]any{"delivery": delivery})
	}
}

func intParam(r *http.Request, name string, fallback int) int {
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
