package sync

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/modes"
)

// maxReplayBytes bounds a replay request: a list of ids or one integration name and a state.
const maxReplayBytes = 1 << 20

// maxReplayIDs bounds how many events one call may name.
const maxReplayIDs = 10_000

// Replayer puts stored events back to pending. *store.Store is the real one.
type Replayer interface {
	ReplayEvents(ctx context.Context, f store.ReplayFilter) (int64, error)
}

type replayRequest struct {
	IDs         []int64 `json:"ids"`
	Integration string  `json:"integration"`
	State       string  `json:"state"`
}

// ReplayHandler serves POST /integrations/v1/events/replay for the service role. The request names
// events by id, or by integration and state ("dead" or "failed"). The events go back to pending with
// no attempts and the worker picks them up. The answer is {"replayed": n}.
func ReplayHandler(r Replayer, serviceKey func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		key := ""
		if serviceKey != nil {
			key = serviceKey()
		}
		if !modes.ServiceRoleBearer(req, key) {
			writeError(w, http.StatusUnauthorized, "service_role_required", "this route needs the service role key")
			return
		}
		filter, msg := readReplay(w, req)
		if msg != "" {
			writeError(w, http.StatusBadRequest, "invalid_request", msg)
			return
		}
		n, err := r.ReplayEvents(req.Context(), filter)
		if err != nil {
			logrus.WithField("component", "integrations.sync").Error("replay failed")
			writeError(w, http.StatusInternalServerError, "replay_failed", "the events could not be replayed")
			return
		}
		writeJSON(w, map[string]int64{"replayed": n})
	})
}

// readReplay decodes and checks a replay request. It returns a message when the request is no good.
func readReplay(w http.ResponseWriter, req *http.Request) (store.ReplayFilter, string) {
	var body replayRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxReplayBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return store.ReplayFilter{}, "the body must be JSON with ids, or integration and state"
	}
	switch {
	case len(body.IDs) > maxReplayIDs:
		return store.ReplayFilter{}, "too many ids in one call"
	case len(body.IDs) > 0 && (body.Integration != "" || body.State != ""):
		return store.ReplayFilter{}, "name ids, or an integration and a state, not both"
	case len(body.IDs) > 0:
		return store.ReplayFilter{IDs: body.IDs}, ""
	case body.Integration == "":
		return store.ReplayFilter{}, "ids, or an integration and a state, are required"
	case body.State != store.EventDead && body.State != store.EventFailed:
		return store.ReplayFilter{}, `state must be "dead" or "failed"`
	}
	return store.ReplayFilter{Integration: body.Integration, State: body.State}, ""
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// writeError replies in the error shape the rest of the integrations routes use.
func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message})
}
