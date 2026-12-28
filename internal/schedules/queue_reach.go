// Whether a queue's function can be called. While it cannot, nothing is received, so no attempt at a
// message is spent on a worker that is away.

package schedules

import (
	"context"
	"net/http"
	"time"
)

const (
	probeWaitMin = time.Second
	probeWaitMax = 30 * time.Second
)

const cannotBeCalled = "the function cannot be called"

// outage is a queue whose function cannot be called: when to ask again, and how long to wait after.
type outage struct {
	next time.Time
	wait time.Duration
}

// reachable reports whether to receive for q. A queue that is down is probed once its wait is over,
// and one whose last call got no good answer is probed before the next receive.
func (d *dispatcher) reachable(q Queue) bool {
	if err := d.invoker.Ready(q.Handler.Function); err != nil {
		d.cannotReach(q, err)
		return false
	}
	d.mu.Lock()
	down, doubted := d.down[q.Name], d.doubted[q.Name]
	waiting := down != nil && d.now().Before(down.next)
	d.mu.Unlock()
	if waiting {
		return false
	}
	if down == nil && !doubted {
		return true
	}
	if err := d.invoker.Probe(d.batches, q.Handler.Function); err != nil {
		d.cannotReach(q, err)
		return false
	}
	d.reached(q.Name)
	return true
}

// cannotReach marks q down before anything was received, and shows it in the history once.
func (d *dispatcher) cannotReach(q Queue, why error) {
	if !d.markDown(q.Name, why.Error()) {
		return
	}
	res := Result{Outcome: OutcomeUnavailable, Reason: cannotBeCalled + ": " + why.Error()}
	d.startRun(q).record(res, &RunDetail{IDs: []string{}})
}

// markDown notes that a queue's function cannot be called, and reports whether that is news.
func (d *dispatcher) markDown(name, why string) bool {
	d.mu.Lock()
	now := d.now()
	down := d.down[name]
	news := down == nil
	if news {
		down = &outage{wait: probeWaitMin}
		d.down[name] = down
	}
	// Asked again before the wait was over says nothing new about how long to wait.
	if !now.Before(down.next) {
		down.next = now.Add(down.wait)
		down.wait = min(down.wait*2, probeWaitMax)
	}
	d.mu.Unlock()
	if news {
		d.log.WithField("queue", name).WithField("reason", why).
			Error("queue handlers: " + cannotBeCalled + ", so messages wait")
	}
	return news
}

// doubt asks for a probe before the next receive.
func (d *dispatcher) doubt(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.doubted[name] = true
}

func (d *dispatcher) reached(name string) {
	d.mu.Lock()
	_, was := d.down[name]
	delete(d.down, name)
	delete(d.doubted, name)
	d.mu.Unlock()
	if was {
		d.log.WithField("queue", name).Info("queue handlers: the function can be called again")
	}
}

// cannotCall is why a call says nothing about its messages, or "" when it was an attempt at them: it
// never got there, or the worker has no such function.
func (d *dispatcher) cannotCall(q Queue, res Result) string {
	if res.Unreached {
		return res.Reason
	}
	if res.Status != http.StatusNotFound {
		return ""
	}
	ctx, cancel := context.WithTimeout(d.batches, queueCallTimeout)
	defer cancel()
	if err := d.invoker.Probe(ctx, q.Handler.Function); err != nil {
		return err.Error()
	}
	return ""
}
