package schedules

import (
	"time"

	"github.com/sirupsen/logrus"
)

// queueRun is one invocation in job history.
type queueRun struct {
	d     *dispatcher
	queue Queue
	id    int64
	start time.Time
}

func (d *dispatcher) startRun(q Queue) queueRun {
	run := queueRun{d: d, queue: q, start: d.now()}
	if st := d.runs(); st != nil {
		ctx, cancel := detachedContext(d.batches)
		defer cancel()
		id, err := st.StartRun(ctx, queueJobPrefix+q.Name, TriggerQueue, run.start)
		if err != nil {
			d.log.WithError(err).Warn("queue handlers: could not record the start of a run")
		}
		run.id = id
	}
	return run
}

// record stores how the run came out and reports how long it took.
func (r queueRun) record(res Result, detail *RunDetail) int64 {
	duration := r.d.now().Sub(r.start).Milliseconds()
	res.Detail = detail
	if st := r.d.runs(); st != nil && r.id != 0 {
		ctx, cancel := detachedContext(r.d.batches)
		defer cancel()
		if err := st.FinishRun(ctx, r.id, r.d.now(), res, duration); err != nil {
			r.d.log.WithError(err).Warn("queue handlers: could not record the end of a run")
		}
	}
	return duration
}

// finish records and logs how the run came out. It never logs what was sent or answered.
func (r queueRun) finish(res Result, detail *RunDetail) {
	entry := r.d.log.WithFields(logrus.Fields{
		"queue": r.queue.Name, "function": r.queue.Handler.Function, "outcome": res.Outcome,
		"duration_ms": r.record(res, detail), "messages": len(detail.IDs),
		"acked": detail.Acked, "retried": detail.Retried, "dead": detail.Dead,
	})
	if res.Status != 0 {
		entry = entry.WithField("status", res.Status)
	}
	if res.Reason != "" {
		entry = entry.WithField("reason", res.Reason)
	}
	if res.Outcome == OutcomeOK {
		entry.Info("queue handler ran")
		return
	}
	entry.Warn("queue handler did not complete")
}
