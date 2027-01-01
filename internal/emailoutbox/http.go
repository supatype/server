package emailoutbox

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/supatype/server/internal/emaildesigns"
	"github.com/supatype/server/internal/utilities"
)

// The size of a history page.
const (
	defaultPage = 50
	maxPage     = 200
)

// Handler is the admin API of sent emails, mounted at /admin/v1/emails/deliveries:
//
//	GET  /                 history, newest first (?email= &status= &limit= &before=)
//	GET  /hour             what was sent this hour, the limit, and what waits for room
//	GET  /{id}             one email with what was written in it and every attempt
//	POST /{id}/send        send it again, or send one that was held or waits
//
// It checks no credential: the gateway wraps it in the service-role check, as it does the designs'.
func (s *Service) Handler() http.Handler {
	r := chi.NewRouter()
	r.Get("/", s.answer("deliveries", s.serveList))
	r.Get("/hour", s.answer("hour", func(r *http.Request) (any, error) { return s.Hour(r.Context()) }))
	r.Get("/{id}", s.answer("delivery", func(r *http.Request) (any, error) {
		return s.Get(r.Context(), chi.URLParam(r, "id"))
	}))
	r.Post("/{id}/send", s.answer("delivery", func(r *http.Request) (any, error) {
		return s.SendAgain(r.Context(), chi.URLParam(r, "id"))
	}))
	return r
}

func (s *Service) serveList(r *http.Request) (any, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	query := r.URL.Query()
	return st.page(r.Context(), Filter{
		Name: query.Get("email"), Status: query.Get("status"),
		Limit:  min(utilities.PositiveQueryInt(r, "limit", defaultPage), maxPage),
		Before: int64(utilities.PositiveQueryInt(r, "before", 0)),
	})
}

// answer writes what a route returns under key, or the status its error stands for.
func (s *Service) answer(key string, route func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := route(r)
		status, says := http.StatusOK, ""
		switch {
		case err == nil:
			utilities.WriteJSON(w, status, map[string]any{key: body})
			return
		case errors.Is(err, ErrNotFound):
			status, says = http.StatusNotFound, err.Error()
		case errors.Is(err, ErrOnItsWay):
			status, says = http.StatusConflict, err.Error()
		case errors.Is(err, emaildesigns.ErrOff):
			status, says = http.StatusServiceUnavailable, err.Error()
		default:
			s.log.WithError(err).Error("a sent email request failed")
			status, says = http.StatusInternalServerError, "could not read or change the sent emails"
		}
		utilities.WriteJSON(w, status, map[string]string{"error": says})
	}
}
