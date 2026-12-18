package tablefeed

import (
	"context"
	"errors"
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
