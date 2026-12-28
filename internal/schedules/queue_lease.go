// The queues have a lock of their own beside the clock's: a replica that stops leading keeps it until
// its batches have ended, so the next one does not work a queue at the same time. A replica that dies
// loses its connection and the lock with it.

package schedules

import "context"

// QueueLockName names the advisory lock of the one replica that works the queues.
const QueueLockName = "supatype.queues.leader"

// leads reports whether this replica may receive: it keeps the clock and holds the queues' lock.
func (d *dispatcher) leads() bool {
	return d.leading() && (d.leader == nil || d.holds.Load())
}

// elect takes or keeps the queues' lock while this replica keeps the clock. It is called by the one
// goroutine that steps.
func (d *dispatcher) elect(ctx context.Context) bool {
	if !d.leading() {
		d.letGo()
		return false
	}
	if d.leader == nil {
		return true
	}
	if d.lease != nil {
		if d.lease.Alive(ctx) {
			return true
		}
		d.drop()
	}
	lease, err := d.leader.TryAcquire(ctx)
	if err != nil {
		d.reportOnce("", "could not ask for the queues' lock", err)
		return false
	}
	if lease == nil {
		return false
	}
	d.lease = lease
	d.holds.Store(true)
	return true
}

// letGo gives the lock back once no batch is running.
func (d *dispatcher) letGo() {
	d.mu.Lock()
	working := len(d.busy) > 0
	d.mu.Unlock()
	if !working {
		d.drop()
	}
}

func (d *dispatcher) drop() {
	if d.lease == nil {
		return
	}
	d.holds.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	d.lease.Release(ctx)
	d.lease = nil
}
