package emaildesigns

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/gofrs/uuid"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/studioauth"
	"github.com/supatype/server/internal/utilities"
)

// maxBodyBytes bounds a request body: the largest design and the fields around it.
const maxBodyBytes = MaxDesignBytes + 4<<10

// The size of a history page.
const (
	defaultPage = 50
	maxPage     = 200
)

// errBadRequest marks a body that is not what the route takes.
var errBadRequest = errors.New("bad request")

// Handler is the admin API of email designs, mounted at /admin/v1/emails:
//
//	GET  /designs                                  every declared or stored email
//	GET  /designs/{name}                           one email, its draft and its published design
//	PUT  /designs/{name}/draft                     {"baseVersion": n, "design": {...}}
//	POST /designs/{name}/publish                   {"version": n}, or no body for the newest
//	GET  /designs/{name}/versions                  history, newest first (?limit= &before=)
//	GET  /designs/{name}/versions/{n}              one version with its design
//	POST /designs/{name}/versions/{n}/restore      copy it to a new draft
//
// It checks no credential. The gateway wraps it in the service-role check, as it does the webhooks
// admin API, because Studio reaches both through the same proxy.
func (s *Service) Handler() http.Handler {
	r := chi.NewRouter()
	r.Get("/designs", answer(s.serveList))
	r.Get("/designs/{name}", answer(s.serveGet))
	r.Put("/designs/{name}/draft", s.withStore(serveSave))
	r.Post("/designs/{name}/publish", s.withStore(servePublish))
	r.Get("/designs/{name}/versions", answer(s.serveHistory))
	r.Get("/designs/{name}/versions/{n}", s.withStore(serveVersion))
	r.Post("/designs/{name}/versions/{n}/restore", s.withStore(serveRestore))
	return r
}

// withStore is answer for a route that needs only the store, and says first that emails are off.
func (s *Service) withStore(route func(*Store, *http.Request) (any, error)) http.HandlerFunc {
	return answer(func(r *http.Request) (any, error) {
		st, err := s.ready()
		if err != nil {
			return nil, err
		}
		return route(st, r)
	})
}

// answer writes what a route returns, or the status its error stands for.
func answer(route func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		body, err := route(r)
		if err != nil {
			writeError(w, err)
			return
		}
		utilities.WriteJSON(w, http.StatusOK, body)
	}
}

func writeError(w http.ResponseWriter, err error) {
	body := map[string]any{"error": err.Error()}
	var conflict *ConflictError
	var tooLarge *http.MaxBytesError
	status := http.StatusInternalServerError
	switch {
	case errors.As(err, &conflict):
		status, body["latestVersion"] = http.StatusConflict, conflict.Latest
	case errors.As(err, &tooLarge):
		status, body["error"] = http.StatusRequestEntityTooLarge, "the request body is too large"
	case errors.Is(err, errBadRequest):
		status = http.StatusBadRequest
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrNotDeclared), errors.Is(err, ErrInvalidDesign):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, ErrOff):
		status = http.StatusServiceUnavailable
	default:
		logrus.WithField("component", "emaildesigns").WithError(err).Error("an email design request failed")
		body["error"] = "could not read or change the email design"
	}
	utilities.WriteJSON(w, status, body)
}

// decode reads one JSON object into out, refusing unknown fields. No body leaves out as it was.
func decode(r *http.Request, out any) error {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return fmt.Errorf("%w: %w", errBadRequest, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return badRequest(err.Error())
	}
	if _, err := dec.Token(); err != io.EOF {
		return badRequest("there is text after the JSON object")
	}
	return nil
}

func badRequest(why string) error { return fmt.Errorf("%w: %s", errBadRequest, why) }

// actor is the Studio user the request acts for, which the Studio proxy names in a header it removes
// from every inbound request. A caller holding the service role key can set it directly, so it is a
// record of who, and never decides what is allowed.
func actor(r *http.Request) string {
	id := r.Header.Get(studioauth.StudioActorHeader)
	if _, err := uuid.FromString(id); err != nil {
		return ""
	}
	return id
}

// pathVersion is the {n} of the path. Anything but a positive number names no version.
func pathVersion(r *http.Request) (int, error) {
	n, err := strconv.ParseInt(chi.URLParam(r, "n"), 10, 32)
	if err != nil || n < 1 {
		return 0, ErrNotFound
	}
	return int(n), nil
}

func (s *Service) serveList(r *http.Request) (any, error) {
	list, err := s.List(r.Context())
	return map[string]any{"designs": list}, err
}

func (s *Service) serveGet(r *http.Request) (any, error) {
	detail, err := s.Get(r.Context(), chi.URLParam(r, "name"))
	return map[string]any{"design": detail}, err
}

func serveSave(st *Store, r *http.Request) (any, error) {
	var body struct {
		BaseVersion *int            `json:"baseVersion"`
		Design      json.RawMessage `json:"design"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	if body.BaseVersion == nil {
		return nil, badRequest("baseVersion is needed: the newest version you started from, or 0")
	}
	v, err := st.SaveDraft(r.Context(), chi.URLParam(r, "name"), *body.BaseVersion, body.Design, actor(r))
	return map[string]any{"version": v}, err
}

func servePublish(st *Store, r *http.Request) (any, error) {
	var body struct {
		Version *int `json:"version"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	n := 0
	if body.Version != nil {
		if n = *body.Version; n < 1 {
			return nil, badRequest("version starts at 1")
		}
	}
	published, err := st.Publish(r.Context(), chi.URLParam(r, "name"), n, actor(r))
	return map[string]any{"live": published}, err
}

func (s *Service) serveHistory(r *http.Request) (any, error) {
	name := chi.URLParam(r, "name")
	st, _, err := s.find(r.Context(), name)
	if err != nil {
		return nil, err
	}
	limit := min(queryInt(r, "limit", defaultPage), maxPage)
	versions, err := st.History(r.Context(), name, limit, queryInt(r, "before", 0))
	return map[string]any{"versions": versions}, err
}

// queryInt is a positive query parameter, or fallback.
func queryInt(r *http.Request, name string, fallback int) int {
	v, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func serveVersion(st *Store, r *http.Request) (any, error) {
	n, err := pathVersion(r)
	if err != nil {
		return nil, err
	}
	v, err := st.Version(r.Context(), chi.URLParam(r, "name"), n)
	return map[string]any{"version": v}, err
}

func serveRestore(st *Store, r *http.Request) (any, error) {
	n, err := pathVersion(r)
	if err != nil {
		return nil, err
	}
	if err := decode(r, &struct{}{}); err != nil {
		return nil, err
	}
	v, err := st.Restore(r.Context(), chi.URLParam(r, "name"), n, actor(r))
	return map[string]any{"version": v}, err
}
