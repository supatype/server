package appmcp

import (
	"fmt"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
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

// ManifestLimits are the caps a project asks for in `mcp_app.limits` (contract section 8.4), as the
// gateway's /app-mcp/models answer carries them. A key that is absent, or below 1, is the deployment
// default.
type ManifestLimits struct {
	PerUserInFlight    int `json:"per_user_in_flight"`
	PerUserPerMinute   int `json:"per_user_per_minute"`
	PerProjectInFlight int `json:"per_project_in_flight"`
}

// clampLogLimit bounds how many projects' clamp lines are remembered, so memory does not grow with
// the number of tenants. Past it the memory is dropped and a project may be logged once more.
const clampLogLimit = 1024

// limitPolicy decides what a project's caps are: what it asked for, else the default, held at the
// ceiling. A project over its ceiling is logged once, not on every call.
type limitPolicy struct {
	defaults Limits
	ceilings Limits
	log      logrus.FieldLogger

	mu     sync.Mutex
	logged map[mcpserver.Tenant]ManifestLimits
}

func newLimitPolicy(defaults, ceilings Limits, log logrus.FieldLogger) *limitPolicy {
	if log == nil {
		log = logrus.StandardLogger()
	}
	return &limitPolicy{defaults: defaults, ceilings: ceilings, log: log, logged: map[mcpserver.Tenant]ManifestLimits{}}
}

// effective is the caps a project is held to. A ceiling below 1 means no ceiling.
func (p *limitPolicy) effective(tenant mcpserver.Tenant, ask ManifestLimits) Limits {
	var over []string
	pick := func(name string, asked, def, ceiling int) int {
		v := def
		if asked >= 1 {
			v = asked
		}
		if ceiling >= 1 && v > ceiling {
			if asked >= 1 {
				over = append(over, fmt.Sprintf("%s %d held at %d", name, asked, ceiling))
			}
			v = ceiling
		}
		return v
	}
	out := Limits{
		PerUserInFlight:    pick("per_user_in_flight", ask.PerUserInFlight, p.defaults.PerUserInFlight, p.ceilings.PerUserInFlight),
		PerUserPerMinute:   pick("per_user_per_minute", ask.PerUserPerMinute, p.defaults.PerUserPerMinute, p.ceilings.PerUserPerMinute),
		PerProjectInFlight: pick("per_project_in_flight", ask.PerProjectInFlight, p.defaults.PerProjectInFlight, p.ceilings.PerProjectInFlight),
	}
	if len(over) > 0 {
		p.logClamp(tenant, ask, over)
	}
	return out
}

func (p *limitPolicy) logClamp(tenant mcpserver.Tenant, ask ManifestLimits, over []string) {
	p.mu.Lock()
	if p.logged[tenant] == ask {
		p.mu.Unlock()
		return
	}
	if len(p.logged) >= clampLogLimit {
		p.logged = map[mcpserver.Tenant]ManifestLimits{}
	}
	p.logged[tenant] = ask
	p.mu.Unlock()
	p.log.WithField("tenant", string(tenant)).Warnf("app MCP limits above the platform ceiling: %v", over)
}

// What a refused call is told. The agent reads these, so each says what to do.
const (
	busyUserMessage    = "too many tool calls in flight for this user, wait for one to finish and retry"
	busyProjectMessage = "too many tool calls in flight for this project, retry shortly"
)

func rateMessage(perMinute int) string {
	return fmt.Sprintf("more than %d tool calls a minute for this user, wait a little and retry", perMinute)
}

// inFlight counts calls in flight per key against a cap given on each call, since the cap is the
// project's own. A key at zero is dropped, so memory follows the calls in flight, not the tenants.
type inFlight struct {
	mu sync.Mutex
	n  map[string]int
}

func newInFlight() *inFlight { return &inFlight{n: map[string]int{}} }

// acquire takes a slot unless the key already has max in flight. max below 1 means no limit.
func (f *inFlight) acquire(key string, max int) (release func(), ok bool) {
	if max < 1 {
		return func() {}, true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n[key] >= max {
		return nil, false
	}
	f.n[key]++
	return func() { f.give(key) }, true
}

func (f *inFlight) give(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n[key]--; f.n[key] <= 0 {
		delete(f.n, key)
	}
}

// callLimits admits or refuses each tool call. A refused call is turned away at once: queueing
// would let a slow gateway pile up requests and hold agents' connections open. It holds the counts
// only; the caps come with each call, from the project's own limits.
type callLimits struct {
	user    *inFlight
	project *inFlight
	rate    *rateWindow
}

func newCallLimits() *callLimits {
	return &callLimits{user: newInFlight(), project: newInFlight(), rate: newRateWindow()}
}

// admit takes the slots a call needs. It returns the function that gives them back, or the reason
// the call is refused. The rate is checked first and costs no slot; a call refused for in-flight
// still counts against it, so a client that floods stays refused.
func (l *callLimits) admit(c mcpserver.Caller, now time.Time, caps Limits) (release func(), refused string) {
	userKey := string(c.Tenant) + "\x00" + c.Sub
	if !l.rate.allow(userKey, now, caps.PerUserPerMinute) {
		return nil, rateMessage(caps.PerUserPerMinute)
	}
	giveUser, ok := l.user.acquire(userKey, caps.PerUserInFlight)
	if !ok {
		return nil, busyUserMessage
	}
	giveProject, ok := l.project.acquire(string(c.Tenant), caps.PerProjectInFlight)
	if !ok {
		giveUser()
		return nil, busyProjectMessage
	}
	return func() { giveProject(); giveUser() }, ""
}

// rateWindow counts each key's calls over the last minute. Memory is bounded: a key with no call
// in the window is dropped, and the map is swept when it grows past sweepAt.
type rateWindow struct {
	mu    sync.Mutex
	calls map[string][]time.Time
}

const (
	rateWindowLength = time.Minute
	sweepAt          = 4096
)

func newRateWindow() *rateWindow {
	return &rateWindow{calls: map[string][]time.Time{}}
}

// allow records a call for the key and reports whether it is within max a minute. max below 1 means
// no limit.
func (w *rateWindow) allow(key string, now time.Time, max int) bool {
	if max < 1 {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.calls) >= sweepAt {
		w.sweepLocked(now)
	}
	recent := keepSince(w.calls[key], now.Add(-rateWindowLength))
	if len(recent) >= max {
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
