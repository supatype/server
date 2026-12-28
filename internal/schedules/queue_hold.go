package schedules

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// holding is the messages a batch has not settled yet, and until when they are surely still held, on
// this server's clock.
type holding struct {
	mu    sync.Mutex
	ids   []string
	until time.Time
}

func newHolding(ids []string, until time.Time) *holding {
	return &holding{ids: slices.Clone(ids), until: until}
}

func (h *holding) extend(until time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.until = until
}

func (h *holding) deadline() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.until
}

func (h *holding) left() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.ids)
}

// drop forgets messages that need no more renewing.
func (h *holding) drop(ids []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ids = slices.DeleteFunc(h.ids, func(id string) bool { return slices.Contains(ids, id) })
}

// keepHidden renews what is held at a third of the queue's visibility until the returned func is
// called, which is after the batch is settled.
func (d *dispatcher) keepHidden(q Queue, member string, held *holding) func() {
	ctx, cancel := context.WithCancel(d.batches)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(max(q.Visibility/3, time.Millisecond))
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				d.renew(ctx, q, member, held)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// renew renews once, trying again quickly while the hold lasts. A try has a short time limit of its
// own, so a lost connection does not use up the hold.
func (d *dispatcher) renew(ctx context.Context, q Queue, member string, held *holding) {
	limit := min(max(q.Visibility/6, 10*time.Millisecond), 5*time.Second)
	pause := min(max(q.Visibility/30, time.Millisecond), time.Second)
	for first := true; ; first = false {
		err := d.renewOnce(ctx, limit, q, member, held)
		if err == nil || ctx.Err() != nil {
			return
		}
		if first {
			d.log.WithError(err).WithField("queue", q.Name).Warn("queue handlers: could not renew a batch")
		}
		if !d.now().Before(held.deadline()) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

func (d *dispatcher) renewOnce(ctx context.Context, limit time.Duration, q Queue, member string, held *holding) error {
	ids := held.left()
	if len(ids) == 0 {
		return nil
	}
	renewals := make([]Ack, len(ids))
	for i, id := range ids {
		renewals[i] = Ack{ID: id, Kind: kindRenew}
	}
	at := d.now()
	try, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	lapsed, err := d.store.Settle(try, q.Name, member, renewals)
	if err != nil {
		return err
	}
	// Nothing held is nothing to extend, and settle's retries must still end.
	if len(lapsed) < len(ids) {
		held.extend(at.Add(q.Visibility))
	}
	// One settled while this ran is refused too, and is not a loss.
	still := held.left()
	lapsed = slices.DeleteFunc(lapsed, func(u Unsettled) bool { return !slices.Contains(still, u.ID) })
	if len(lapsed) > 0 {
		d.log.WithFields(logrus.Fields{"queue": q.Name, "lapsed": len(lapsed)}).
			Warn("queue handlers: some messages are no longer held")
	}
	return nil
}
