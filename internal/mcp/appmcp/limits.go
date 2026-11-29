package appmcp

import (
	"fmt"
	"sync"
	"time"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// Limits are the caps on the app MCP, all per replica of this service (plan decision A6). The
// Studio MCP's cap of 8 per project is far too low for thousands of end users, so the app surface
// has its own: per user and per project.
type Limits struct {
	// PerUserInFlight caps one user's tool calls in flight.
	PerUserInFlight int
	// PerUserPerMinute caps one user's tool calls in any minute.
	PerUserPerMinute int
	// PerProjectInFlight caps a project's tool calls in flight across its users.
	PerProjectInFlight int
}

// DefaultLimits are 2 in flight and 60 a minute per user, and 64 in flight per project.
func DefaultLimits() Limits {
	return Limits{PerUserInFlight: 2, PerUserPerMinute: 60, PerProjectInFlight: 64}
}

// What a refused call is told. The agent reads these, so each says what to do.
const (
	busyUserMessage    = "too many tool calls in flight for this user, wait for one to finish and retry"
	busyProjectMessage = "too many tool calls in flight for this project, retry shortly"
)

func rateMessage(perMinute int) string {
	return fmt.Sprintf("more than %d tool calls a minute for this user, wait a little and retry", perMinute)
}

// callLimits admits or refuses each tool call. A refused call is turned away at once: queueing
// would let a slow gateway pile up requests and hold agents' connections open.
type callLimits struct {
	perMinute int
	user      *mcpserver.Limiter
	project   *mcpserver.Limiter
	rate      *rateWindow
}

func newCallLimits(l Limits) *callLimits {
	return &callLimits{
		perMinute: l.PerUserPerMinute,
		user:      mcpserver.NewLimiter(l.PerUserInFlight),
		project:   mcpserver.NewLimiter(l.PerProjectInFlight),
		rate:      newRateWindow(l.PerUserPerMinute),
	}
}

// admit takes the slots a call needs. It returns the function that gives them back, or the reason
// the call is refused. The rate is checked first and costs no slot; a call refused for in-flight
// still counts against it, so a client that floods stays refused.
func (l *callLimits) admit(c mcpserver.Caller, now time.Time) (release func(), refused string) {
	userKey := string(c.Tenant) + "\x00" + c.Sub
	if !l.rate.allow(userKey, now) {
		return nil, rateMessage(l.perMinute)
	}
	giveUser, ok := l.user.Acquire(userKey)
	if !ok {
		return nil, busyUserMessage
	}
	giveProject, ok := l.project.Acquire(string(c.Tenant))
	if !ok {
		giveUser()
		return nil, busyProjectMessage
	}
	return func() { giveProject(); giveUser() }, ""
}

// rateWindow counts each key's calls over the last minute. Memory is bounded: a key with no call
// in the window is dropped, and the map is swept when it grows past sweepAt.
type rateWindow struct {
	max int

	mu    sync.Mutex
	calls map[string][]time.Time
}

const (
	rateWindowLength = time.Minute
	sweepAt          = 4096
)

func newRateWindow(max int) *rateWindow {
	return &rateWindow{max: max, calls: map[string][]time.Time{}}
}

// allow records a call for the key and reports whether it is within the rate. max below 1 means
// no limit.
func (w *rateWindow) allow(key string, now time.Time) bool {
	if w.max < 1 {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.calls) >= sweepAt {
		w.sweepLocked(now)
	}
	recent := keepSince(w.calls[key], now.Add(-rateWindowLength))
	if len(recent) >= w.max {
		w.calls[key] = recent
		return false
	}
	w.calls[key] = append(recent, now)
	return true
}

func (w *rateWindow) sweepLocked(now time.Time) {
	cutoff := now.Add(-rateWindowLength)
	for k, times := range w.calls {
		if recent := keepSince(times, cutoff); len(recent) == 0 {
			delete(w.calls, k)
		} else {
			w.calls[k] = recent
		}
	}
}

// keepSince returns the times after cutoff, which are in order, so the old ones are a prefix.
func keepSince(times []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(times) && !times[i].After(cutoff) {
		i++
	}
	return times[i:]
}
