package siterebuild

import "time"

// Action is what the loop does about the pending row.
type Action int

const (
	// Wait: not yet, or not at all.
	Wait Action = iota
	// Fire: send it now.
	Fire
	// Hold: it is due but over the hourly limit; it stays pending until HeldUntil.
	Hold
)

// Facts is everything Decide looks at, so the decision is a pure function of them.
type Facts struct {
	Now     time.Time
	Pending *Row
	// Sending is true while another row is being sent.
	Sending bool
	Paused  bool
	// Limit is rebuilds allowed per hour, zero for no limit.
	Limit int
	// SentInWindow is how many rows were sent in the last hour, and OldestInWindow when the oldest was.
	SentInWindow   int
	OldestInWindow *time.Time
}

// Decision is Decide's answer. HeldUntil is set only for Hold.
type Decision struct {
	Action    Action
	HeldUntil time.Time
}

// Decide says whether the pending row fires. It fires when nothing is being sent, the trigger is not
// paused, the row is quiet (30 seconds since its last change), capped (5 minutes since its first) or
// manual, and the hourly limit has room. Over the limit it is held until the oldest send falls out of
// the window, and never dropped (D5).
func Decide(f Facts) Decision {
	if f.Pending == nil || f.Sending || f.Paused || !due(f.Pending, f.Now) {
		return Decision{Action: Wait}
	}
	if f.Limit > 0 && f.SentInWindow >= f.Limit && f.OldestInWindow != nil {
		return Decision{Action: Hold, HeldUntil: f.OldestInWindow.Add(Window)}
	}
	return Decision{Action: Fire}
}

// due is whether the row has waited long enough: quiet, capped or manual.
func due(row *Row, now time.Time) bool {
	return row.Manual ||
		!now.Before(row.LastChangeAt.Add(Quiet)) ||
		!now.Before(row.FirstChangeAt.Add(Cap))
}

// RetryWait is how long to wait before the next attempt after attempt n failed (n counts from 1), or
// false when the attempts are spent. A target's own Retry-After, when it gave one, replaces the wait.
func RetryWait(n int, retryAfter time.Duration) (time.Duration, bool) {
	if n < 1 || n > len(retryWaits) {
		return 0, false
	}
	if retryAfter > 0 {
		return retryAfter, true
	}
	return retryWaits[n-1], true
}
