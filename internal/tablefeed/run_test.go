package tablefeed

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
)

func fastTiming() Timing {
	return Timing{RetryFirst: time.Millisecond, RetryMax: 5 * time.Millisecond, Rand: func() float64 { return 0 }}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestRunDeliversMessagesToTheFeed(t *testing.T) {
	ks := keyspacetest.New()
	f, _ := newTestFeed()
	f.now = time.Now
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); Run(ctx, f, ks, fastTiming()) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "the subscription", func() bool { return ks.Subscribers(Channel) == 1 })
	if f.Live() {
		t.Fatal("live before any message")
	}
	ks.PublishPayload(Channel, msg("postgres", "e1", 1, 1000, false))
	waitFor(t, "the feed to go live", f.Live)
}

func TestRunSubscribesAgainAfterTheConnectionDrops(t *testing.T) {
	ks := keyspacetest.New()
	f, _ := newTestFeed()
	f.now = time.Now
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); Run(ctx, f, ks, fastTiming()) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "the first subscription", func() bool { return ks.Subscribers(Channel) == 1 })
	ks.PublishPayload(Channel, msg("postgres", "e1", 1, 1000, false))
	waitFor(t, "live", f.Live)
	before, _ := f.Part([]string{"public.company"}, false)

	ks.Drop(errors.New("connection lost"))
	waitFor(t, "the subscription to be made again", func() bool {
		return ks.Subscribers(Channel) == 1 && !f.Live()
	})
	ks.PublishPayload(Channel, msg("postgres", "e1", 2, 1000, false))
	waitFor(t, "live again", f.Live)
	if after, _ := f.Part([]string{"public.company"}, false); after == before {
		t.Error("writes may have been missed while the subscription was down, but the generation did not move")
	}
}

func TestRunStopsWhenTheContextIsDone(t *testing.T) {
	ks := keyspacetest.New()
	ks.SubscribeErr = errors.New("refused")
	f, _ := newTestFeed()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); Run(ctx, f, ks, fastTiming()) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// The moment a subscription is lost the feed cannot be trusted: writes announced in the gap are gone. It
// must not wait out the retry delay, or the liveness window, to say so.
func TestRunMarksTheFeedDownAtOnceWhenTheSubscriptionIsLost(t *testing.T) {
	ks := keyspacetest.New()
	f := NewFeed("postgres", nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	slow := Timing{RetryFirst: time.Hour, RetryMax: time.Hour, Rand: func() float64 { return 0 }}
	go func() { defer close(done); Run(ctx, f, ks, slow) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "the subscription", func() bool { return ks.Subscribers(Channel) == 1 })
	ks.PublishPayload(Channel, msg("postgres", "e1", 1, 1000, false))
	waitFor(t, "live", f.Live)
	before := part(t, f, "public.company")

	ks.Drop(errors.New("connection lost"))
	waitFor(t, "the feed to be marked down", func() bool { return !f.Live() })
	f.Subscribed()
	f.Message(msg("postgres", "e1", 2, 1000, false))
	if part(t, f, "public.company") == before {
		t.Error("the drop did not move the generation")
	}
}

// The map of counts must not grow with every table name ever announced.
func TestTheCountsAreBounded(t *testing.T) {
	f, _ := newTestFeed()
	f.Subscribed()
	f.Message(msg("postgres", "e1", 1, 1000, false))
	before := part(t, f, "public.company")
	for i := 0; i < 12; i++ {
		tables := make([]string, 0, 1000)
		for j := 0; j < 1000; j++ {
			tables = append(tables, fmt.Sprintf("public.t_%d_%d", i, j))
		}
		f.Message(msg("postgres", "e1", uint64(2+i), 1000, false, tables...))
	}
	f.mu.RLock()
	n := len(f.versions)
	f.mu.RUnlock()
	if n >= 12000 {
		t.Errorf("%d counts kept, want a bounded number", n)
	}
	if part(t, f, "public.company") == before {
		t.Error("counts were forgotten without moving the generation, so an old answer would match again")
	}
}
