package gateway

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/bodybudget"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/utilities"
)

// What a call is told that got no turn, or no room for its body.

const (
	// How many seconds a refused call is told to wait: for one of the user's own calls to finish, or for a
	// busy project to clear.
	retryAfterOwnCalls = 1
	retryAfterBusy     = 5

	// statusClientClosed is what a call is logged as when its caller left before it had an answer. No
	// standard status says so; this is the one nginx uses.
	statusClientClosed = 499

	reasonUserBodies = "user_bodies"
	reasonBodies     = "bodies"
	reasonBodiesFull = "bodies_waiting"
)

// noTurn is the body of the gateway's own refusal. Error is stable, Limit is the number that decided it, and
// Message has that number in it, for an MCP that knows no more than to pass the body on.
type noTurn struct {
	Error   string `json:"error"`
	Reason  string `json:"reason"`
	Lane    string `json:"lane,omitempty"`
	Limit   int64  `json:"limit"`
	Message string `json:"message"`
	// BeforeHookRan says that the write did not happen, but the hook that runs before it did.
	BeforeHookRan bool `json:"before_hook_ran,omitempty"`
}

func (n noTurn) write(w http.ResponseWriter, retry int) {
	n.Error = proxy.CodeTooManyCalls
	if n.BeforeHookRan {
		n.Message += ". " + hookRanText
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	w.Header().Set(proxy.AppMCPLineRefusedHeader, "true")
	utilities.WriteJSON(w, http.StatusTooManyRequests, n)
}

// writeLaneRefusal answers a call that got no turn. Its own work has not run.
func writeLaneRefusal(w http.ResponseWriter, l *lane, ref *laneRefusal, hookRan bool) {
	if ref.reason == laneAbandoned {
		writeAbandoned(w)
		return
	}
	body := noTurn{Reason: ref.reason, Lane: l.name, Limit: int64(ref.limit), Message: laneMessage(ref), BeforeHookRan: hookRan}
	retry := retryAfterBusy
	if ref.reason == laneUserFull || ref.reason == laneUserBusy {
		retry = retryAfterOwnCalls
	}
	body.write(w, retry)
}

// writeAbandoned is for the access log: the caller has gone.
func writeAbandoned(w http.ResponseWriter) {
	utilities.WriteJSON(w, statusClientClosed, map[string]string{"error": laneAbandoned})
}

func laneMessage(ref *laneRefusal) string {
	waited := ref.waited.Round(100 * time.Millisecond)
	switch ref.reason {
	case laneUserFull:
		return fmt.Sprintf("this user already has %d calls running or waiting, the most one user may have at once: let some finish first", ref.limit)
	case laneUserBusy:
		return fmt.Sprintf("this user's own calls were running for the whole %s this call waited, and one user may run at most %d of this kind at once", waited, ref.limit)
	case laneFull:
		return fmt.Sprintf("%d calls are already waiting in this project, the most it holds", ref.limit)
	}
	return fmt.Sprintf("the project was busy for the whole %s this call waited: it runs at most %d calls of this kind at once", waited, ref.limit)
}

// writeBodyRefusal answers a call there was no room for: its body, or what that body takes once it is taken
// apart. The call has not run, but for its before hook when hookRan says so.
func writeBodyRefusal(w http.ResponseWriter, ref *bodybudget.Refusal, hookRan bool) {
	body, retry := noTurn{Reason: reasonBodies, Limit: ref.Limit, BeforeHookRan: hookRan}, retryAfterBusy
	kib := ref.Limit >> 10
	switch ref.Reason {
	case bodybudget.Abandoned:
		writeAbandoned(w)
		return
	case bodybudget.OwnShare:
		body.Reason, retry = reasonUserBodies, retryAfterOwnCalls
		body.Message = fmt.Sprintf("this user's calls already hold as much data as one user may send at once (%d KiB): let some finish first, or send less in each", kib)
	case bodybudget.LineFull:
		body.Reason = reasonBodiesFull
		body.Message = fmt.Sprintf("%d calls with as much data as this one are already waiting to be read, the most the project holds: send less in one call, or try again shortly", ref.Limit)
	default:
		body.Message = fmt.Sprintf("the project's calls already hold as much data as it takes in at once (%d KiB): send less in one call, or try again shortly", kib)
	}
	body.write(w, retry)
}

// projectCaps is the project's own mcp_app.limits, as they apply to a lane.
func (a *appMCP) projectCaps(r *http.Request) projectCaps {
	m := a.manifestFor(r)
	if m == nil || m.MCPApp == nil || m.MCPApp.Limits == nil {
		return projectCaps{}
	}
	ask := projectCaps{perUser: m.MCPApp.Limits.PerUserInFlight, perProject: m.MCPApp.Limits.PerProjectInFlight}
	a.logHeldCaps(ask)
	return ask
}

// logHeldCaps says once, for each pair of caps a project asks for, where the line runs fewer than that.
func (a *appMCP) logHeldCaps(ask projectCaps) {
	if _, told := a.capsTold.LoadOrStore(ask, true); told {
		return
	}
	var held []string
	for _, l := range []*lane{a.line.rest, a.line.functions, a.line.transactions} {
		limit, userLimit, _ := l.capsFor(ask)
		if ask.perProject > limit {
			held = append(held, fmt.Sprintf("per_project_in_flight %d held at %d (%s)", ask.perProject, limit, l.name))
		}
		if ask.perUser > userLimit {
			held = append(held, fmt.Sprintf("per_user_in_flight %d held at %d (%s)", ask.perUser, userLimit, l.name))
		}
	}
	if len(held) > 0 {
		logrus.Warnf("app MCP limits above what this gateway runs at once: %v", held)
	}
}
