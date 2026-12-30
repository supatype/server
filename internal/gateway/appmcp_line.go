package gateway

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/utilities"
)

// Where an app MCP call waits its turn. A call goes in once it has passed every check that can refuse it
// (the proof, the token, its session, what the developer exposed, the arguments) and before anything is
// run for it. It makes one trip through one lane and nothing it does needs a second turn: a function it
// runs calls the project's API with an ordinary user token, which is not an app MCP call.
//
// Nothing else is in the line. The app MCP's short routes (verify, models, key, origins) and the
// project's own API traffic never come here.

// callLine is the project's lanes. They are apart so that what is slow in one cannot hold up another, and
// every cap, the per-user one included, is counted per lane for the same reason: a user with ten slow
// functions running can still read.
type callLine struct {
	// rest feeds PostgREST, whose connections the project's normal API shares.
	rest *lane
	// functions feeds the functions worker.
	functions *lane
	// transactions feeds the transaction pool (internal/txwrite): SQL tools, bulk and nested writes.
	transactions *lane
}

func newCallLine(cfg *config.Config) callLine {
	set := cfg.AppMCPLine()
	lane := func(name string, size, userMax int) *lane {
		return newLane(laneConfig{
			name: name, size: size, perUser: set.PerUser, userMax: userMax, waitingPerUser: set.WaitingPerUser,
			maxWaiting: set.MaxWaiting, maxWait: proxy.AppMCPLineWait,
		})
	}
	return callLine{
		rest:      lane("data", set.Rest, 0),
		functions: lane("functions", set.Functions, 0),
		// The transaction path holds each user to one connection (txwrite.userSlots). A second turn for the
		// same user would only wait there, keep another user out and then answer busy.
		transactions: lane("transactions", set.Transactions, 1),
	}
}

// takeTurn gets the call its turn in l, or answers why it has none. The caller gives the turn back
// with leave, deferred, once its whole answer is written. What was checked before a wait can have changed
// during it, so a call that waited is held to the switch, the token's expiry and its session again.
func (a *appMCP) takeTurn(w http.ResponseWriter, r *http.Request, l *lane, sub string) (*laneTurn, bool) {
	turn, refused := l.enter(r.Context(), sub, a.projectCaps(r))
	if refused != nil {
		writeLaneRefusal(w, l, refused)
		return nil, false
	}
	if !turn.waited {
		return turn, true
	}
	if _, on := a.app(r); !on {
		turn.leave()
		writeAppOff(w)
		return nil, false
	}
	if _, ref := a.authenticate(r, bearerToken(r)); ref != nil {
		turn.leave()
		writeAppRefusal(w, ref)
		return nil, false
	}
	return turn, true
}

// projectCaps is the project's own mcp_app.limits, as they apply to a lane.
func (a *appMCP) projectCaps(r *http.Request) projectCaps {
	m := a.manifestFor(r)
	if m == nil || m.MCPApp == nil || m.MCPApp.Limits == nil {
		return projectCaps{}
	}
	return projectCaps{perUser: m.MCPApp.Limits.PerUserInFlight, perProject: m.MCPApp.Limits.PerProjectInFlight}
}

// How many seconds a refused call is told to wait: for one of the user's own calls to finish, or for a
// busy project to clear.
const (
	retryAfterOwnCalls = 1
	retryAfterBusy     = 5
)

// writeLaneRefusal answers a call that got no turn. Nothing has run for it. The body has a stable code, the
// number that decided it and a sentence with that number in it, for an MCP that knows no more than to
// pass the body on.
func writeLaneRefusal(w http.ResponseWriter, l *lane, ref *laneRefusal) {
	if ref.reason == laneAbandoned {
		// The caller has gone, so this is for the access log.
		utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": laneAbandoned})
		return
	}
	retry, message := retryAfterBusy, ""
	switch ref.reason {
	case laneUserFull:
		retry = retryAfterOwnCalls
		message = fmt.Sprintf("this user already has %d calls running or waiting, the most one user may have at once: let some finish first", ref.limit)
	case laneFull:
		message = fmt.Sprintf("%d calls are already waiting in this project, the most it holds", ref.limit)
	default:
		message = fmt.Sprintf("the project was busy for the whole %d seconds this call waited: it runs at most %d calls of this kind at once",
			int(l.maxWait.Seconds()), ref.limit)
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	utilities.WriteJSON(w, http.StatusTooManyRequests, map[string]any{
		"error": proxy.CodeTooManyCalls, "reason": ref.reason, "lane": l.name, "limit": ref.limit, "message": message,
	})
}
