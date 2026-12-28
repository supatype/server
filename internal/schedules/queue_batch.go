package schedules

import (
	"context"
	"slices"
	"time"

	"github.com/sirupsen/logrus"
)

// queuePass is one emptying of one queue, under one member name.
type queuePass struct {
	queue, member string
	received      bool
}

// batch receives and works one batch. It reports whether to go on to the next.
func (d *dispatcher) batch(p *queuePass) bool {
	q, ok := d.active(p.queue)
	// Asked first: receiving for a function that cannot be called would spend the messages' attempts.
	if !ok || !d.reachable(q) {
		return false
	}
	room, err := d.memory.reserve(d.receiving, d.worstCase(q))
	if err != nil {
		return false
	}
	defer room.release()
	// Asked again: the wait for room can be long.
	if q, ok = d.active(p.queue); !ok || !d.claim(q.Name) {
		return false
	}
	got := d.take(q, p.member)
	room.resize(int64(got.bytes))
	if got.count() == 0 {
		return false
	}
	p.received = true
	d.deadLetterOversize(q, p.member, got)
	return d.workAll(q, p.member, got)
}

// worstCase is the most a batch of q can hold, short of a message put on it past the send limit.
func (d *dispatcher) worstCase(q Queue) int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.large[q.Name] {
		return maxBatchBytes
	}
	return min(int64(q.Handler.Batch)*maxSentBytes, maxBatchBytes)
}

// mayInvoke reports whether a batch already received is still to be worked: while the queue is still
// this replica's, and if it is stopping while drain time is left. Leadership is not asked: the lock
// keeps the next leader off the queue, and releasing would spend an attempt.
func (d *dispatcher) mayInvoke(queue string) bool {
	d.mu.Lock()
	stopping, drainEnds := d.stopping, d.drainEnds
	mine := d.locks == nil || d.held[queue]
	d.mu.Unlock()
	if !mine || !stopping {
		return mine
	}
	return d.batches.Err() == nil && (drainEnds.IsZero() || time.Until(drainEnds) >= min(time.Second, d.grace/2))
}

// workAll works what was received, keeping all of it hidden until each part is settled. More than
// one part means a message over the queues.send limit was put on the queue some other way.
func (d *dispatcher) workAll(q Queue, member string, got taken) bool {
	parts := splitByBytes(got.messages)
	held := newHolding(detailOf(got.messages).IDs, got.started.Add(q.Visibility))
	defer d.keepHidden(q, member, held)()
	for i, part := range parts {
		if !d.mayInvoke(q.Name) {
			return false
		}
		if !d.work(q, member, part, held) {
			if i+1 < len(parts) {
				d.release(q.Name, member)
			}
			return false
		}
	}
	return true
}

// work is one invocation: call the function, settle by its answer, record the run. It reports whether
// the batch was settled.
func (d *dispatcher) work(q Queue, member string, messages []Message, held *holding) bool {
	detail := detailOf(messages)
	run := d.startRun(q)
	res, body := d.invoke(q, messages)
	if d.batches.Err() != nil {
		run.finish(Result{Outcome: OutcomeUnavailable, Reason: "the server stopped before the function finished"}, detail)
		return false
	}
	if why := d.cannotCall(q, res); why != "" {
		d.markDown(q.Name, why)
		run.finish(Result{Outcome: OutcomeUnavailable, Reason: cannotBeCalled + ": " + why}, detail)
		d.release(q.Name, member)
		return false
	}
	if res.Outcome == OutcomeUnavailable {
		d.doubt(q.Name)
	}
	return d.conclude(q, member, run, res, body, detail, held)
}

// conclude settles a batch by what its call came to, and records the run.
func (d *dispatcher) conclude(q Queue, member string, run queueRun, res Result, body []byte,
	detail *RunDetail, held *holding,
) bool {
	acks, res, ignored := decide(res, body, detail.IDs)
	if ignored > 0 {
		d.log.WithFields(logrus.Fields{"queue": q.Name, "ignored": ignored}).
			Warn("queue handlers: the function named ids that are not in the batch")
	}
	d.capDelays(q, acks)
	unsettled, err := d.settle(q, member, acks, held)
	held.drop(detail.IDs)
	if err != nil {
		run.finish(Result{Outcome: OutcomeError, Reason: settleReason(err)}, detail)
		return false
	}
	d.count(q.Name, detail, acks, unsettled)
	if detail.Acked+detail.Retried+detail.Dead == 0 {
		run.finish(Result{Outcome: OutcomeError, Reason: "no message could be settled: they were no longer held"}, detail)
		return false
	}
	run.finish(res, detail)
	return true
}

// detailOf is a run's record before anything is settled: the batch's ids.
func detailOf(messages []Message) *RunDetail {
	detail := &RunDetail{IDs: make([]string, len(messages))}
	for i, m := range messages {
		detail.IDs[i] = m.ID
	}
	return detail
}

// invoke calls the handler's function with the batch.
func (d *dispatcher) invoke(q Queue, messages []Message) (Result, []byte) {
	body, err := batchBody(q.Name, messages)
	if err != nil {
		return Result{Outcome: OutcomeError, Reason: "encoding the messages: " + err.Error()}, nil
	}
	return d.invoker.InvokeBatch(d.batches, BatchCall{
		Job: queueJobPrefix + q.Name, Function: q.Handler.Function,
		Timeout: time.Duration(q.Handler.Timeout) * time.Millisecond, Body: body,
	})
}

// release gives back what the member still holds on the queue.
func (d *dispatcher) release(queue, member string) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	if err := d.store.Release(ctx, queue, member); err != nil {
		d.log.WithError(err).WithField("queue", queue).Warn("queue handlers: could not release the messages held")
	}
}

// receiveFailed says why a receive failed, unless it failed because a push removed the queue.
func (d *dispatcher) receiveFailed(ctx context.Context, name string, cause error) {
	queues, err := d.store.Queues(ctx)
	if err == nil && !slices.ContainsFunc(queues, func(q Queue) bool { return q.Name == name }) {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.queues, name)
		return
	}
	d.reportOnce(name, "could not receive", cause)
}
