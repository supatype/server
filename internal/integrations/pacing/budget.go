// Package pacing keeps a per tenant call budget for the outside services integrations talk to. It
// learns the budget from what the service itself reports (a response header, or a field of the
// response body, as the definition's connection.budget names) and tells a caller how long to wait
// before the next call.
//
// The budget lives in memory on each replica. Replicas do not share it: each learns from its own
// responses, which is enough to stop a burst and costs no database write. The hand-out route reads
// it so a caller in another process can pace itself too.
package pacing

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
)

const (
	// DefaultWait is how long a caller waits when the service said it has nothing left but did not
	// say when that changes.
	DefaultWait = time.Second
	// MaxWait caps any wait, so one odd reset value cannot park a caller for an hour.
	MaxWait = time.Minute
	// epochFloor separates a reset given as seconds from now from one given as a unix time.
	epochFloor = 1e9
)

// Reading is the last budget the outside service reported for a tenant.
type Reading struct {
	// Remaining is how many units are left.
	Remaining float64
	// ResetAt is when the budget refills. Zero when the service did not say.
	ResetAt time.Time
	// UpdatedAt is when the reading was taken.
	UpdatedAt time.Time
}

type budgetKey struct{ integration, tenant string }

// Budgets holds the latest Reading of every integration and tenant seen by this process.
type Budgets struct {
	mu   sync.Mutex
	now  func() time.Time
	last map[budgetKey]Reading
}

// NewBudgets returns an empty set. now is the clock; nil means time.Now.
func NewBudgets(now func() time.Time) *Budgets {
	if now == nil {
		now = time.Now
	}
	return &Budgets{now: now, last: map[budgetKey]Reading{}}
}

// Record stores a reading, replacing the earlier one for the same integration and tenant.
func (b *Budgets) Record(integration, tenant string, r Reading) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.last[budgetKey{integration, tenant}] = r
}

// Reading returns the last reading for an integration and tenant.
func (b *Budgets) Reading(integration, tenant string) (Reading, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.last[budgetKey{integration, tenant}]
	return r, ok
}

// Wait is how long a caller should wait before a call that costs cost units. It is zero when the
// last reading leaves enough, or when the refill time it named has passed.
func (b *Budgets) Wait(integration, tenant string, cost float64) time.Duration {
	r, ok := b.Reading(integration, tenant)
	if !ok || r.Remaining >= cost {
		return 0
	}
	now := b.now()
	var wait time.Duration
	if r.ResetAt.IsZero() {
		wait = DefaultWait - now.Sub(r.UpdatedAt)
	} else {
		wait = r.ResetAt.Sub(now)
	}
	return min(max(wait, 0), MaxWait)
}

// FromHeaders reads a reading out of response headers, for a budget of style "headers". The second
// result is false when the remaining header is absent or not a number.
func FromHeaders(bud spec.Budget, h http.Header, now time.Time) (Reading, bool) {
	if bud.Style != "headers" || bud.Remaining == "" {
		return Reading{}, false
	}
	remaining, ok := parseNumber(h.Get(bud.Remaining))
	if !ok {
		return Reading{}, false
	}
	r := Reading{Remaining: remaining, UpdatedAt: now}
	if bud.Reset != "" {
		r.ResetAt = parseReset(h.Get(bud.Reset), now)
	}
	return r, true
}

// FromBody reads a reading out of a decoded JSON response body, for a budget of style "body". The
// second result is false when the path leads nowhere or to something that is not a number.
func FromBody(bud spec.Budget, body any, now time.Time) (Reading, bool) {
	if bud.Style != "body" || bud.Path == "" {
		return Reading{}, false
	}
	v, ok := spec.Get(body, bud.Path)
	if !ok {
		return Reading{}, false
	}
	var remaining float64
	switch n := v.(type) {
	case float64:
		remaining, ok = n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case string:
		remaining, ok = parseNumber(n)
	default:
		ok = false
	}
	if !ok {
		return Reading{}, false
	}
	return Reading{Remaining: remaining, UpdatedAt: now}, true
}

func parseNumber(s string) (float64, bool) {
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return n, true
}

// parseReset reads a refill time given as seconds from now, as a unix time, or as an HTTP date. It
// returns the zero time for anything else.
func parseReset(s string, now time.Time) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if n, ok := parseNumber(s); ok {
		switch {
		case n < 0:
			return time.Time{}
		case n >= epochFloor:
			return time.Unix(int64(n), 0)
		}
		return now.Add(time.Duration(n * float64(time.Second)))
	}
	if t, err := http.ParseTime(s); err == nil {
		return t
	}
	return time.Time{}
}
