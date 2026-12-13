package siterebuild

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"time"

	"github.com/gofrs/uuid"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
	"github.com/supatype/server/internal/utilities"
)

// Access judges a call and says who made it. It has written the refusal when it returns false.
type Access = func(w http.ResponseWriter, r *http.Request, need studioauth.SiteRebuildNeed) (string, bool)

// Base is where the routes live.
const Base = "/admin/site-rebuilds"

const (
	defaultListLimit = 50
	maxListLimit     = 200
	testTimeout      = 2 * outbound.AttemptTimeout
)

// Handler serves the routes of the build contract (10.5). Every answer is { "data": ... } or
// { "error", "message" }.
func (s *Service) Handler(access Access) http.Handler {
	mux := http.NewServeMux()
	route := func(pattern string, need studioauth.SiteRebuildNeed, fn func(http.ResponseWriter, *http.Request, string)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			who, ok := access(w, r, need)
			if ok {
				fn(w, r, who)
			}
		})
	}
	route("GET "+Base, studioauth.RebuildRead, s.list)
	route("POST "+Base, studioauth.RebuildNow, s.request)
	route("POST "+Base+"/test", studioauth.RebuildDeploy, s.test)
	route("POST "+Base+"/resume", studioauth.RebuildDeploy, s.resume)
	route("GET "+Base+"/{id}", studioauth.RebuildRead, s.get)
	route("POST "+Base+"/{id}/deployed", studioauth.RebuildServiceOnly, s.deployed)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "no such content rebuild route")
	})
	return mux
}

// envelope is every answer's shape: the data under one key.
type envelope[T any] struct {
	Data T `json:"data"`
}

func reply[T any](w http.ResponseWriter, status int, data T) {
	utilities.WriteJSONNoStore(w, status, envelope[T]{Data: data})
}

// listView is the list route's answer: the trigger's state and the latest rebuilds.
type listView struct {
	State    stateView `json:"state"`
	Rebuilds []Row     `json:"rebuilds"`
}

// resumeView is the resume route's answer.
type resumeView struct {
	Paused bool `json:"paused"`
}

func fail(w http.ResponseWriter, status int, code, message string) {
	utilities.WriteJSONNoStore(w, status, map[string]string{"error": code, "message": message})
}

// admit is the open store, or answers 503 rebuilds_unavailable.
func (s *Service) admit(w http.ResponseWriter) *Store {
	st, why := s.ready()
	if st == nil {
		fail(w, http.StatusServiceUnavailable, "rebuilds_unavailable", "content rebuilds are not available on this server: "+why)
	}
	return st
}

// targetView is what the state says of the target: its kind, and a GitHub repo or a webhook host.
// Never a webhook's full URL, which may be the secret. A URL held in the environment shows the
// variable's name.
type targetView struct {
	Kind   string `json:"kind"`
	Repo   string `json:"repo,omitempty"`
	Host   string `json:"host,omitempty"`
	URLEnv string `json:"urlEnv,omitempty"`
}

type stateView struct {
	Target        *targetView `json:"target"`
	Watching      []string    `json:"watching"`
	Paused        bool        `json:"paused"`
	NextVisibleAt *time.Time  `json:"nextVisibleAt"`
	LimitPerHour  int         `json:"limitPerHour"`
}

// stateOf is what the list route says about the trigger.
func (s *Service) stateOf(ctx context.Context, st *Store) (stateView, error) {
	state, err := st.LoadState(ctx)
	m := s.manifest()
	view := stateView{Watching: []string{}, Paused: state.PausedAt != nil, NextVisibleAt: state.NextVisibleAt, LimitPerHour: m.Limits.SiteRebuildLimit()}
	if t := m.SiteRebuildTarget; t != nil {
		view.Target = viewOfTarget(t)
	}
	for _, entry := range m.SiteRebuild {
		view.Watching = append(view.Watching, entry.Model)
	}
	sort.Strings(view.Watching)
	return view, err
}

func (s *Service) list(w http.ResponseWriter, r *http.Request, _ string) {
	limit := defaultListLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxListLimit {
			fail(w, http.StatusBadRequest, "validation_error", "limit must be a number from 1 to 200")
			return
		}
		limit = n
	}
	st := s.admit(w)
	if st == nil {
		return
	}
	state, err := s.stateOf(r.Context(), st)
	rows, rerr := st.List(r.Context(), limit)
	if err != nil || rerr != nil {
		fail(w, http.StatusInternalServerError, "internal_error", "could not read the rebuilds")
		return
	}
	reply(w, http.StatusOK, listView{State: state, Rebuilds: rows})
}

func (s *Service) get(w http.ResponseWriter, r *http.Request, _ string) {
	st := s.admit(w)
	id, ok := rowID(w, r)
	if st == nil || !ok {
		return
	}
	row, err := st.Get(r.Context(), id)
	s.answerRow(w, http.StatusOK, row, err)
}

// rowID is the id in the path, or a 404 for one that cannot name a row.
func rowID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := uuid.FromString(r.PathValue("id"))
	if err != nil {
		fail(w, http.StatusNotFound, "not_found", "no such rebuild")
		return "", false
	}
	return id.String(), true
}

func (s *Service) answerRow(w http.ResponseWriter, status int, row *Row, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		fail(w, http.StatusNotFound, "not_found", "no such rebuild")
	case errors.Is(err, ErrNotSent):
		fail(w, http.StatusConflict, "not_sent", "that rebuild was never sent, so nothing can have deployed for it")
	case err != nil:
		fail(w, http.StatusInternalServerError, "internal_error", "could not read the rebuild")
	default:
		reply(w, status, row)
	}
}

// request is "Rebuild now": the pending row fires without waiting for quiet.
func (s *Service) request(w http.ResponseWriter, r *http.Request, who string) {
	st := s.admit(w)
	if st == nil || !s.hasTarget(w) {
		return
	}
	row, err := st.RequestManual(r.Context(), who, s.now())
	s.answerRow(w, http.StatusAccepted, row, err)
}

func (s *Service) hasTarget(w http.ResponseWriter) bool {
	if s.manifest().SiteRebuildTarget == nil {
		fail(w, http.StatusConflict, "no_target", "no rebuild target is set: add build.rebuild.target to supatype.config.ts and push")
		return false
	}
	return true
}

type testView struct {
	Outcome outbound.Outcome `json:"outcome"`
	Status  int              `json:"status"`
}

// test sends one request that is not stored, so a target can be checked before any content changes.
func (s *Service) test(w http.ResponseWriter, r *http.Request, _ string) {
	if s.admit(w) == nil || !s.hasTarget(w) {
		return
	}
	id := uuid.Must(uuid.NewV4()).String()
	body, err := TestPayloadFor(id, s.deps.Project, s.deps.Environment, s.now())
	if err != nil {
		fail(w, http.StatusInternalServerError, "internal_error", "could not build the test request")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), testTimeout)
	defer cancel()
	res := s.deps.Sender.Send(ctx, outbound.Delivery{ID: id, Attempt: 1, Body: body})
	if res.Status == 0 && res.Outcome != outbound.Delivered {
		fail(w, http.StatusBadGateway, "target_unreachable", "the target gave no answer: "+res.Reason)
		return
	}
	reply(w, http.StatusOK, testView{Outcome: res.Outcome, Status: res.Status})
}

func (s *Service) resume(w http.ResponseWriter, r *http.Request, _ string) {
	st := s.admit(w)
	if st == nil {
		return
	}
	if err := st.ClearPaused(r.Context()); err != nil {
		fail(w, http.StatusInternalServerError, "internal_error", "could not resume")
		return
	}
	reply(w, http.StatusOK, resumeView{Paused: false})
}

// deployed is the self-host control plane reporting that a version is live.
func (s *Service) deployed(w http.ResponseWriter, r *http.Request, _ string) {
	st := s.admit(w)
	id, ok := rowID(w, r)
	if st == nil || !ok {
		return
	}
	var body struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&body); err != nil || body.Version == "" {
		fail(w, http.StatusBadRequest, "validation_error", "the body must be {\"version\": \"...\"}")
		return
	}
	row, err := st.MarkDeployed(r.Context(), id, body.Version, s.now())
	s.answerRow(w, http.StatusOK, row, err)
}

// viewOfTarget keeps the host of a webhook and drops the rest of its address. A URL held in the
// environment is shown by the variable's name, and by its host when the variable is set.
func viewOfTarget(t *proxy.SiteRebuildTarget) *targetView {
	view := &targetView{Kind: t.Kind, Repo: t.Repo}
	if t.Kind != proxy.SiteRebuildWebhook {
		return view
	}
	if t.URLEnv != nil {
		view.URLEnv = t.URLEnv.Env
	}
	if address, err := t.WebhookURL(config.IntegrationSecret); err == nil {
		if u, perr := url.Parse(address); perr == nil {
			view.Host = u.Host
		}
	}
	return view
}
