package siterebuild

import (
	"testing"
	"time"

	"github.com/supatype/server/internal/changelog"
)

var t0 = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

func pendingRow(first, last time.Time, manual bool) *Row {
	return &Row{Status: StatusPending, FirstChangeAt: first, LastChangeAt: last, Manual: manual}
}

func TestDecide(t *testing.T) {
	hourAgo := t0.Add(-40 * time.Minute)
	cases := []struct {
		name  string
		facts Facts
		want  Action
		until time.Time
	}{
		{"nothing pending", Facts{Now: t0}, Wait, time.Time{}},
		{"still noisy", Facts{Now: t0, Pending: pendingRow(t0.Add(-time.Minute), t0.Add(-29*time.Second), false)}, Wait, time.Time{}},
		{"quiet for 30 seconds", Facts{Now: t0, Pending: pendingRow(t0.Add(-time.Minute), t0.Add(-30*time.Second), false)}, Fire, time.Time{}},
		{"capped at 5 minutes of nonstop editing", Facts{Now: t0, Pending: pendingRow(t0.Add(-5*time.Minute), t0.Add(-time.Second), false)}, Fire, time.Time{}},
		{"just short of the cap", Facts{Now: t0, Pending: pendingRow(t0.Add(-299*time.Second), t0.Add(-time.Second), false)}, Wait, time.Time{}},
		{"manual does not wait for quiet", Facts{Now: t0, Pending: pendingRow(t0, t0, true)}, Fire, time.Time{}},
		{"paused", Facts{Now: t0, Paused: true, Pending: pendingRow(t0.Add(-time.Hour), t0.Add(-time.Hour), true)}, Wait, time.Time{}},
		{"one already sending", Facts{Now: t0, Sending: true, Pending: pendingRow(t0.Add(-time.Hour), t0.Add(-time.Hour), false)}, Wait, time.Time{}},
		{"under the hourly limit", Facts{Now: t0, Limit: 2, SentInWindow: 1, OldestInWindow: &hourAgo, Pending: pendingRow(t0.Add(-time.Hour), t0.Add(-time.Hour), false)}, Fire, time.Time{}},
		{"over the hourly limit is held until the oldest leaves the window", Facts{Now: t0, Limit: 2, SentInWindow: 2, OldestInWindow: &hourAgo, Pending: pendingRow(t0.Add(-time.Hour), t0.Add(-time.Hour), false)}, Hold, hourAgo.Add(time.Hour)},
		{"manual is held by the limit too", Facts{Now: t0, Limit: 1, SentInWindow: 1, OldestInWindow: &hourAgo, Pending: pendingRow(t0, t0, true)}, Hold, hourAgo.Add(time.Hour)},
		{"no limit means none", Facts{Now: t0, Limit: 0, SentInWindow: 500, OldestInWindow: &hourAgo, Pending: pendingRow(t0.Add(-time.Hour), t0.Add(-time.Hour), false)}, Fire, time.Time{}},
	}
	for _, c := range cases {
		got := Decide(c.facts)
		if got.Action != c.want || !got.HeldUntil.Equal(c.until) {
			t.Errorf("%s: got %+v, want action %d until %v", c.name, got, c.want, c.until)
		}
	}
}

func TestRetryWaitsFollowTheContract(t *testing.T) {
	for n, want := range map[int]time.Duration{1: 30 * time.Second, 2: 90 * time.Second, 3: 8 * time.Minute} {
		if got, ok := RetryWait(n, 0); !ok || got != want {
			t.Errorf("after attempt %d: %v %v, want %v", n, got, ok, want)
		}
	}
	if _, ok := RetryWait(4, 0); ok {
		t.Error("four attempts in all: none after the fourth")
	}
	if got, ok := RetryWait(1, 3*time.Minute); !ok || got != 3*time.Minute {
		t.Errorf("a target's Retry-After replaces the wait, got %v", got)
	}
	if MaxAttempts != 4 {
		t.Errorf("MaxAttempts = %d", MaxAttempts)
	}
}

func TestParseLSNOrdersAcrossTheHighWord(t *testing.T) {
	a, _ := changelog.ParseLSN("0/FFFFFFFF")
	b, _ := changelog.ParseLSN("1/0")
	c, _ := changelog.ParseLSN("1/A")
	if !(a < b && b < c) {
		t.Errorf("%d %d %d out of order", a, b, c)
	}
	if _, err := changelog.ParseLSN("nonsense"); err == nil {
		t.Error("nonsense was accepted")
	}
}
