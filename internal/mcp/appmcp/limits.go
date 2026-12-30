package appmcp

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// Limits are the caps on the app MCP, all per replica of this service (plan decision A6). The
// Studio MCP's cap of 8 per project is far too low for thousands of end users, so the app surface
// has its own: per user and per project.
//
// The in-flight caps are what protects a project's database only in front of a gateway that keeps no
// line of its own. A gateway that does (Manifest.Line) shares its connections out between users itself,
// with one count for the project, and the calls sent to it are held to LineCaps instead.
type Limits struct {
	// PerUserInFlight caps one user's tool calls in flight.
	PerUserInFlight int
	// PerUserPerMinute caps one user's tool calls in any minute.
	PerUserPerMinute int
	// PerProjectInFlight caps a project's tool calls in flight across its users.
	PerProjectInFlight int
	// FirstCalls is the part of PerProjectInFlight kept for users with nothing in flight, so a few users at
	// their own cap do not shut out everybody else.
	FirstCalls int
}

// DefaultLimits are 2 in flight and 60 a minute per user, and 64 in flight per project.
func DefaultLimits() Limits {
	return Limits{PerUserInFlight: 2, PerUserPerMinute: 60, PerProjectInFlight: 64}
}

// LineCaps bound the calls, running and waiting, this replica has open to a gateway that keeps a line.
// They protect this service, which many projects share, and not the project's database: a call that waits
// holds a goroutine, a connection and its arguments, and no answer yet.
type LineCaps struct {
	// PerUser is one user's calls. The gateway holds 30 of one kind for a user (10 running and 20 waiting),
	// so the default leaves room for a few of another kind beside a full burst.
	PerUser int
	// PerProject is a project's calls across its users. A quarter of them is kept for users with nothing in
	// flight. The default lets three users send 30 each at once.
	PerProject int
}

// DefaultLineCaps are 40 calls a user and 128 a project.
func DefaultLineCaps() LineCaps { return LineCaps{PerUser: 40, PerProject: 128} }

// over is the caps for a gateway that keeps a line: these for what is in flight, and the rate of l.
func (c LineCaps) over(l Limits) Limits {
	return Limits{
		PerUserInFlight: c.PerUser, PerUserPerMinute: l.PerUserPerMinute,
		PerProjectInFlight: c.PerProject, FirstCalls: c.PerProject / 4,
	}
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
	line     LineCaps
	log      logrus.FieldLogger

	mu     sync.Mutex
	logged map[mcpserver.Tenant]ManifestLimits
}

func newLimitPolicy(defaults, ceilings Limits, line LineCaps, log logrus.FieldLogger) *limitPolicy {
	if log == nil {
		log = logrus.StandardLogger()
	}
	if line == (LineCaps{}) {
		line = DefaultLineCaps()
	}
	return &limitPolicy{defaults: defaults, ceilings: ceilings, line: line, log: log, logged: map[mcpserver.Tenant]ManifestLimits{}}
}

// forManifest is the caps a project's calls are held to here. Behind a line the project's own in-flight
// caps are the gateway's to keep, so they are neither applied nor judged against the ceiling.
func (p *limitPolicy) forManifest(tenant mcpserver.Tenant, mf Manifest) Limits {
	if !mf.Line.Kept() {
		return p.effective(tenant, mf.Limits)
	}
	return p.line.over(p.effective(tenant, ManifestLimits{PerUserPerMinute: mf.Limits.PerUserPerMinute}))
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
func busyUserMessage(max int) string {
	return fmt.Sprintf("too many tool calls in flight for this user (at most %d at once): this one did not run, so wait for one to finish and retry", max)
}

func busyProjectMessage(max int) string {
	return fmt.Sprintf("too many tool calls in flight for this project (at most %d at once): this one did not run, so retry shortly", max)
}

func attemptsMessage(perMinute int) string {
	return fmt.Sprintf("more than %d tool calls a minute for this user, refused ones included: stop and wait a minute before calling again", perMinute)
}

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

// acquire takes a slot unless the key already has max in flight, and says how many the key has with it. max
// below 1 means no limit.
func (f *inFlight) acquire(key string, max int) (release func(), held int, ok bool) {
	if max < 1 {
		return func() {}, 0, true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n[key] >= max {
		return nil, f.n[key], false
	}
	f.n[key]++
	return func() { f.give(key) }, f.n[key], true
}

func (f *inFlight) give(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n[key]--; f.n[key] <= 0 {
		delete(f.n, key)
	}
}

// callLimits admits or refuses each tool call. A refused call is turned away at once: a call waits its
// turn at the project's gateway, where there is one count for the project, and never here. It holds the
// counts only; the caps come with each call.
type callLimits struct {
	user    *inFlight
	project *inFlight
	rate    *rateWindow
	// attempts counts every call, the refused ones too, against attemptsPerCall times the rate.
	attempts *rateWindow
}

// attemptsPerCall is how many times over a user may call in a minute when refused calls are counted.
const attemptsPerCall = 5

func newCallLimits() *callLimits {
	return &callLimits{user: newInFlight(), project: newInFlight(), rate: newRateWindow(), attempts: newRateWindow()}
}

// admission is an admitted call's hold on its limits.
type admission struct {
	// release gives back the slots the call holds.
	release func()
	// uncount takes the call out of the user's minute, for one the gateway's line refused.
	uncount func()
}

// userKeyOf is what a user's calls are counted under.
func userKeyOf(id mcpserver.Identity) string { return string(id.Project.Tenant) + "\x00" + id.Sub }

// attempt counts one more call of the user, whatever becomes of it, and reports whether they may make it.
func (l *callLimits) attempt(id mcpserver.Identity, now time.Time, caps Limits) bool {
	return l.attempts.allow(userKeyOf(id), now, caps.PerUserPerMinute*attemptsPerCall)
}

// admit takes the slots a call needs, or says why the call is refused. The rate is counted last, so a call
// refused for any reason costs the user nothing of their minute. The attempts are counted first, so a
// client that ignores refusals does not go on for ever.
func (l *callLimits) admit(c mcpserver.Caller, now time.Time, caps Limits) (admitted admission, refused string) {
	userKey := userKeyOf(c.Identity)
	if !l.attempt(c.Identity, now, caps) {
		return admission{}, attemptsMessage(caps.PerUserPerMinute * attemptsPerCall)
	}
	giveUser, mine, ok := l.user.acquire(userKey, caps.PerUserInFlight)
	if !ok {
		return admission{}, busyUserMessage(caps.PerUserInFlight)
	}
	room := caps.PerProjectInFlight
	if mine > 1 {
		room -= caps.FirstCalls
	}
	giveProject, _, ok := l.project.acquire(string(c.Tenant), room)
	if !ok {
		giveUser()
		return admission{}, busyProjectMessage(caps.PerProjectInFlight)
	}
	release := func() { giveProject(); giveUser() }
	if !l.rate.allow(userKey, now, caps.PerUserPerMinute) {
		release()
		return admission{}, rateMessage(caps.PerUserPerMinute)
	}
	return admission{release: release, uncount: func() { l.rate.giveBack(userKey, now) }}, ""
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

// giveBack takes one call recorded at the given time out of the key's window.
func (w *rateWindow) giveBack(key string, at time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	times := w.calls[key]
	if i := slices.IndexFunc(times, at.Equal); i >= 0 {
		w.calls[key] = slices.Delete(times, i, i+1)
	}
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
