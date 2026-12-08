package mcpserver

import "sync"

// busyMessage is what a tool call is refused with when its project already has the
// most calls it may have in flight.
const busyMessage = "too many tool calls in flight for this project, retry shortly"

// Limiter caps the tool calls one key has in flight: a project for the project MCP, whatever the
// caller picks for another service. A call over the cap is refused straight away: queueing would
// let a slow gateway pile up requests and hold agents' connections open. A nil Limiter admits
// everything.
type Limiter[K comparable] struct {
	max      int
	mu       sync.Mutex
	inFlight map[K]int
}

// NewLimiter returns a limiter of max calls per key. max below 1 means no limit, and is nil.
func NewLimiter[K comparable](max int) *Limiter[K] {
	if max < 1 {
		return nil
	}
	return &Limiter[K]{max: max, inFlight: map[K]int{}}
}

// Acquire takes a slot for the key. It returns the function that gives the slot back, and false
// when the key is at its cap. A nil limiter always admits.
func (l *Limiter[K]) Acquire(key K) (release func(), ok bool) {
	if l == nil {
		return func() {}, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight[key] >= l.max {
		return nil, false
	}
	l.inFlight[key]++
	return func() { l.give(key) }, true
}

func (l *Limiter[K]) give(key K) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight[key]--; l.inFlight[key] <= 0 {
		delete(l.inFlight, key)
	}
}
