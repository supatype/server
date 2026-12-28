// Each queue has a lock of its own, taken by the replica that keeps the clock. A replica that stops
// leading gives an idle queue's lock back at once and a busy one's when its batch ends, so the next
// replica never works a queue at the same time. A replica that dies loses its locks with its
// connection.

package schedules

import "context"

// claim takes or checks this replica's lock on a queue.
func (d *dispatcher) claim(name string) bool {
	if d.locks == nil {
		return d.leading()
	}
	if !d.leading() {
		return false
	}
	held, err := d.locks.Lock(d.batches, name)
	if err != nil {
		d.reportOnce(name, "could not take the queue's lock", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if held {
		d.held[name] = true
	} else {
		delete(d.held, name)
	}
	return held
}

// unclaim gives a queue's lock back.
func (d *dispatcher) unclaim(name string) {
	d.mu.Lock()
	held := d.held[name]
	delete(d.held, name)
	d.mu.Unlock()
	if !held {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	d.locks.Unlock(ctx, name)
}

// unclaimIdle gives back the locks of the queues no pass is working. Each is marked busy meanwhile,
// so a wake cannot start on a lock that is being given back.
func (d *dispatcher) unclaimIdle() {
	d.mu.Lock()
	var idle []string
	for name := range d.held {
		if !d.busy[name] {
			d.busy[name] = true
			idle = append(idle, name)
		}
	}
	d.mu.Unlock()
	for _, name := range idle {
		d.unclaim(name)
		d.mu.Lock()
		delete(d.busy, name)
		delete(d.again, name)
		d.mu.Unlock()
	}
}
