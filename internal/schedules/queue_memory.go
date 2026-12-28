// The messages held in memory, across every queue, are bounded by one budget. A batch takes its
// share before it receives, so waiting for room spends no attempt at a message.

package schedules

import (
	"context"
	"slices"
	"sync"

	"github.com/supatype/server/internal/memlimit"
)

const (
	// serverShare is left to the rest of the server, and containerShare is the part of what remains
	// that messages may take. Measured, each byte of message held costs two to three in memory with
	// the collector's headroom, so the queues stay near three eighths of what remains.
	serverShare    = 32 << 20
	containerShare = 8
	// maxQueueBytes is the budget where the container has no limit, and the most anywhere.
	maxQueueBytes = 64 << 20
)

// budgetFor is the budget in a container limited to limit bytes. It is never under one full batch.
func budgetFor(limit int64, limited bool) int64 {
	if !limited {
		return maxQueueBytes
	}
	return min(max((limit-serverShare)/containerShare, maxBatchBytes), maxQueueBytes)
}

func queueBudget(configured int64) int64 {
	if configured > 0 {
		return configured
	}
	return budgetFor(memlimit.Container())
}

// byteBudget hands out bytes first come, first served, so a large batch is not passed over by small
// ones for ever.
type byteBudget struct {
	mu         sync.Mutex
	size, used int64
	waiting    []*reservation
}

// reservation is one batch's share. ready is closed once it has been granted.
type reservation struct {
	budget *byteBudget
	bytes  int64
	ready  chan struct{}
}

func newByteBudget(size int64) *byteBudget { return &byteBudget{size: size} }

// reserve waits for n bytes, or for the whole budget when n is more.
func (b *byteBudget) reserve(ctx context.Context, n int64) (*reservation, error) {
	r := &reservation{budget: b, bytes: min(n, b.size), ready: make(chan struct{})}
	b.mu.Lock()
	b.waiting = append(b.waiting, r)
	b.grant()
	b.mu.Unlock()
	select {
	case <-r.ready:
		return r, nil
	case <-ctx.Done():
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if i := slices.Index(b.waiting, r); i >= 0 {
		b.waiting = slices.Delete(b.waiting, i, i+1)
	} else {
		b.used -= r.bytes
	}
	b.grant()
	return nil, ctx.Err()
}

// grant lets the waiters in from the front while there is room. The caller holds mu.
func (b *byteBudget) grant() {
	for len(b.waiting) > 0 && b.used+b.waiting[0].bytes <= b.size {
		r := b.waiting[0]
		b.waiting = b.waiting[1:]
		b.used += r.bytes
		close(r.ready)
	}
}

// resize makes the share what is really held. It can only be more when a message was put on a queue
// past the queues.send limit; that is counted at once, and others wait for it.
func (r *reservation) resize(n int64) {
	r.budget.mu.Lock()
	defer r.budget.mu.Unlock()
	r.budget.used += n - r.bytes
	r.bytes = n
	r.budget.grant()
}

func (r *reservation) release() { r.resize(0) }
