package tablefeed

import (
	"context"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"
)

// Source is a keyspace that can be subscribed to with payloads: a keyspace.Client in a running server.
type Source interface {
	SubscribeMessages(ctx context.Context, channel string, onSubscribed func(), onMessage func(payload string)) error
}

// Timing paces the subscription. After a failure the wait before subscribing again doubles from
// RetryFirst up to RetryMax, spread so gateways that lost the same keyspace do not all return at once.
type Timing struct {
	RetryFirst, RetryMax time.Duration
	// Rand returns a value in [0,1). Nil means math/rand.
	Rand func() float64
}

// DefaultTiming is what a running server uses.
var DefaultTiming = Timing{RetryFirst: time.Second, RetryMax: 30 * time.Second}

const maxJitter = 0.5

func (t Timing) jittered(wait time.Duration) time.Duration {
	r := rand.Float64() // #nosec G404 -- retry jitter, not security-sensitive
	if t.Rand != nil {
		r = t.Rand()
	}
	return wait + time.Duration(float64(wait)*maxJitter*r)
}

// Run keeps the feed subscribed on src until ctx is done, subscribing again after every failure. While
// it is down the feed goes quiet and the cache bypasses, which is why no failure here is fatal.
func Run(ctx context.Context, f *Feed, src Source, t Timing) {
	wait := t.RetryFirst
	for ctx.Err() == nil {
		var confirmed atomic.Bool
		err := src.SubscribeMessages(ctx, Channel, func() { confirmed.Store(true); f.Subscribed() }, f.Message)
		// Before anything else, and before the wait: the gap has started.
		f.Dropped()
		if ctx.Err() != nil {
			return
		}
		if confirmed.Load() {
			wait = t.RetryFirst
		}
		sleep := t.jittered(wait)
		logrus.WithError(err).WithField("retry_in", sleep).
			Debug("tablefeed: subscription lost, the response cache bypasses until it is back")
		select {
		case <-ctx.Done():
			return
		case <-time.After(sleep):
		}
		wait = min(wait*2, t.RetryMax)
	}
}
