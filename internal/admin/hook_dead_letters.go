package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/utilities"
)

// Where an operator reaches the dead letters of after hooks, under /admin/v1.
const (
	hookDeadLettersPath        = "/hooks/dead-letters"
	hookDeadLettersReplayPath  = "/hooks/dead-letters/replay"
	hookDeadLettersDiscardPath = "/hooks/dead-letters/discard"
	// maxActionBody bounds the JSON a replay or discard reads.
	maxActionBody = 1 << 20
)

// deadLettersFor resolves the service per request: the listener is supplied by option after the
// handler is built, and is absent where after hooks stay on the request path.
type deadLettersFor func() *changelog.DeadLetters

func mountHookDeadLetterRoutes(mux *http.ServeMux, get deadLettersFor) {
	mux.HandleFunc(hookDeadLettersPath, only(http.MethodGet, withDeadLetters(get, listDeadLetters)))
	mux.HandleFunc(hookDeadLettersReplayPath, only(http.MethodPost, withDeadLetters(get, replayDeadLetters)))
	mux.HandleFunc(hookDeadLettersDiscardPath, only(http.MethodPost, withDeadLetters(get, discardDeadLetters)))
}

// withDeadLetters answers 503 when this server keeps no dead letters.
func withDeadLetters(get deadLettersFor, next func(http.ResponseWriter, *http.Request, *changelog.DeadLetters)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var svc *changelog.DeadLetters
		if get != nil {
			svc = get()
		}
		if svc == nil {
			writeErr(w, http.StatusServiceUnavailable, "this server does not keep after-hook dead letters")
			return
		}
		next(w, r, svc)
	}
}

type deadLetterPage struct {
	DeadLetters []changelog.DeadLetter `json:"deadLetters"`
	// Next is the id to pass as `after` for the next page, or absent on the last one.
	Next int64 `json:"next,omitempty"`
}

func listDeadLetters(w http.ResponseWriter, r *http.Request, svc *changelog.DeadLetters) {
	q := r.URL.Query()
	after, err1 := optionalInt(q.Get("after"))
	limit, err2 := optionalInt(q.Get("limit"))
	if err := errors.Join(err1, err2); err != nil {
		writeErr(w, http.StatusBadRequest, "after and limit must be whole numbers")
		return
	}
	f := changelog.ListFilter{Function: q.Get("function"), Table: q.Get("table"), After: after, Limit: int(limit)}
	letters, err := svc.List(r.Context(), f)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	page := deadLetterPage{DeadLetters: letters}
	if page.DeadLetters == nil {
		page.DeadLetters = []changelog.DeadLetter{}
	}
	if n := len(letters); n > 0 && n >= effectiveLimit(f.Limit) {
		page.Next = letters[n-1].ID
	}
	utilities.WriteJSON(w, http.StatusOK, page)
}

// effectiveLimit is the page size ListFilter settles on for a requested limit.
func effectiveLimit(limit int) int {
	switch {
	case limit <= 0:
		return changelog.DefaultListLimit
	case limit > changelog.MaxListLimit:
		return changelog.MaxListLimit
	}
	return limit
}

func optionalInt(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	return strconv.ParseInt(s, 10, 64)
}

// selectorBody is what replay and discard read: the ids, or the hook's function for all of its.
type selectorBody struct {
	IDs      []int64 `json:"ids"`
	Function string  `json:"function"`
}

func readSelector(w http.ResponseWriter, r *http.Request) (changelog.Selector, bool) {
	var body selectorBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxActionBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "body must be JSON with ids and/or function")
		return changelog.Selector{}, false
	}
	sel := changelog.Selector{IDs: body.IDs, Function: body.Function}
	if err := sel.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return changelog.Selector{}, false
	}
	return sel, true
}

func replayDeadLetters(w http.ResponseWriter, r *http.Request, svc *changelog.DeadLetters) {
	sel, ok := readSelector(w, r)
	if !ok {
		return
	}
	report, err := svc.Replay(r.Context(), sel)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if report.Results == nil {
		report.Results = []changelog.ReplayResult{}
	}
	utilities.WriteJSON(w, http.StatusOK, report)
}

func discardDeadLetters(w http.ResponseWriter, r *http.Request, svc *changelog.DeadLetters) {
	sel, ok := readSelector(w, r)
	if !ok {
		return
	}
	n, err := svc.Discard(r.Context(), sel)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	utilities.WriteJSON(w, http.StatusOK, map[string]int64{"discarded": n})
}
