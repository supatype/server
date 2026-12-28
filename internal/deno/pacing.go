package deno

import (
	"errors"
	"time"
)

const (
	backoffInitial = 1 * time.Second
	backoffMax     = 30 * time.Second

	// freeRestarts is how many requests for a new process are met at once when they come soon after
	// each other. Saving a function makes one, and that must feel immediate.
	freeRestarts = 3
	// settledAfter is how long a process has run for its request to be a new save, not a loop.
	settledAfter = 5 * time.Second
	// askedMax is short because the next start may be the one that has the fix.
	askedMax = 5 * time.Second
)

// errRestartAsked is how a process ended because it asked for a new one is reported.
var errRestartAsked = errors.New("deno: the worker asked for a new process")

// pacing is how long to wait before each next start. A crash waits twice as long as the one before. A
// process that asked to be replaced is replaced at once, but a function that asks each time it is
// loaded would then be restarted for ever as fast as Deno starts, so past freeRestarts those wait too.
// `supatype functions serve` paces its worker the same way (restart-pacing.ts).
type pacing struct {
	crash time.Duration // what the next crash waits
	soon  int           // requests in a row that each came soon after a start
}

func newPacing() *pacing {
	return &pacing{crash: backoffInitial}
}

// next is the wait after a process that ended with err, having run for ran. Only a clean exit starts
// the crash backoff over: a worker that asks between crashes is still one that crashes.
func (p *pacing) next(err error, ran time.Duration) time.Duration {
	if errors.Is(err, errRestartAsked) {
		return p.asked(ran)
	}
	if err == nil {
		p.crash = backoffInitial
		return 0
	}
	wait := p.crash
	p.crash = min(wait*2, backoffMax)
	return wait
}

func (p *pacing) asked(ran time.Duration) time.Duration {
	if ran >= settledAfter {
		p.soon = 0
	}
	p.soon++
	wait := time.Duration(0)
	for i := freeRestarts; i < p.soon && wait < askedMax; i++ {
		wait = min(max(wait*2, backoffInitial), askedMax)
	}
	return wait
}
