package deno

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestAskedRestartsAreSlowedOnlyWhenTheyRepeat(t *testing.T) {
	p := newPacing()
	var got []time.Duration
	for range 8 {
		got = append(got, p.next(errRestartAsked, 100*time.Millisecond))
	}
	want := []time.Duration{0, 0, 0, 1 * time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	if !slices.Equal(got, want) {
		t.Errorf("waits = %v, want %v", got, want)
	}

	// A process that ran for a while asks because a file was saved.
	for i := range freeRestarts {
		ran := time.Duration(0)
		if i == 0 {
			ran = settledAfter
		}
		if wait := p.next(errRestartAsked, ran); wait != 0 {
			t.Errorf("save %d after a settled run waited %s", i+1, wait)
		}
	}
	if wait := p.next(errRestartAsked, 0); wait != backoffInitial {
		t.Errorf("the loop that followed waited %s, want %s", wait, backoffInitial)
	}
}

func TestARequestDoesNotStartTheCrashBackoffOver(t *testing.T) {
	p := newPacing()
	crash := errors.New("exit status 1")

	first := p.next(crash, 0)
	p.next(errRestartAsked, settledAfter)
	if second := p.next(crash, 0); first != backoffInitial || second != 2*backoffInitial {
		t.Errorf("crashes around a request waited %s and %s, want %s and %s", first, second, backoffInitial, 2*backoffInitial)
	}

	for range 8 {
		p.next(crash, 0)
	}
	if wait := p.next(crash, 0); wait != backoffMax {
		t.Errorf("a long crash loop waits %s, want %s", wait, backoffMax)
	}
	p.next(nil, 0)
	if wait := p.next(crash, 0); wait != backoffInitial {
		t.Errorf("the first crash after a clean exit waits %s, want %s", wait, backoffInitial)
	}
}
