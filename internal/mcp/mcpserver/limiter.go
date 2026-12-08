package mcpserver

import "sync"

// busyMessage is what a tool call is refused with when its project already has the
// most calls it may have in flight.
const busyMessage = "too many tool calls in flight for this project, retry shortly"

// limiter caps the tool calls one project has in flight. A call over the cap is
// refused straight away: queueing would let a slow gateway pile up requests and
// hold agents' connections open.
type limiter struct {
	max      int
	mu       sync.Mutex
	inFlight map[Tenant]int
}

// newLimiter returns a limiter of max calls per project. max below 1 means no
// limit, and is a nil limiter.
func newLimiter(max int) *limiter {
	if max < 1 {
		return nil
	}
	return &limiter{max: max, inFlight: map[Tenant]int{}}
}

// acquire takes a slot for the project. It returns the function that gives the
// slot back, and false when the project is at its cap. A nil limiter always
// admits.
func (l *limiter) acquire(t Tenant) (release func(), ok bool) {
	if l == nil {
		return func() {}, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight[t] >= l.max {
		return nil, false
	}
	l.inFlight[t]++
	return func() { l.give(t) }, true
}

func (l *limiter) give(t Tenant) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight[t]--; l.inFlight[t] <= 0 {
		delete(l.inFlight, t)
	}
}

// InFlightLimiter is the limiter for a service whose cap is not per project, such as the platform MCP's
// per account cap. The key is whatever the cap is per. A nil limiter always admits.
type InFlightLimiter struct{ l *limiter }

// NewInFlightLimiter returns a limiter of max calls per key. max below 1 means no limit.
func NewInFlightLimiter(max int) *InFlightLimiter { return &InFlightLimiter{l: newLimiter(max)} }

// Acquire takes a slot for key. It returns the function that gives the slot back, and false when the
// key is at its cap.
func (f *InFlightLimiter) Acquire(key string) (release func(), ok bool) {
	if f == nil {
		return func() {}, true
	}
	return f.l.acquire(Tenant(key))
}

// BusyMessage is what a call is refused with when its key is at the cap.
const BusyMessage = "too many tool calls in flight for this account, retry shortly"
