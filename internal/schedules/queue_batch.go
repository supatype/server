package schedules

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"
)

// queuePass is one emptying of one queue, under one member name.
type queuePass struct {
	queue, member string
	received      bool
}

// hidden is until when the batch's messages are surely still held, on this server's clock.
type hidden struct {
	mu    sync.Mutex
	until time.Time
}

func (h *hidden) extend(until time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.until = until
}

func (h *hidden) deadline() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.until
}

// batch receives and works one batch. It reports whether to go on to the next.
func (d *dispatcher) batch(p *queuePass) bool {
	q, ok := d.active(p.queue)
	if !ok {
		return false
	}
	// Asked first: receiving for a function that cannot be called would spend the messages' attempts.
	if err := d.invoker.Ready(q.Handler.Function); err != nil {
		d.reportOnce(q.Name, "the function cannot be called, so messages wait", err)
		return false
	}
	ctx, cancel := context.WithTimeout(d.batches, queueCallTimeout)
	defer cancel()
	start := d.now()
	messages, err := d.store.Receive(ctx, q.Name, p.member, q.Handler.Batch)
	if err != nil {
		d.receiveFailed(ctx, q.Name, err)
		return false
	}
	if len(messages) == 0 {
		return false
	}
	p.received = true
	if d.halted() {
		return false
	}
	return d.work(q, p.member, messages, &hidden{until: start.Add(q.Visibility)})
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

// work is one invocation: call the function, settle by its answer, record the run. It reports whether
// the batch was settled.
func (d *dispatcher) work(q Queue, member string, messages []Message, held *hidden) bool {
	detail := detailOf(messages)
	run := d.startRun(q)
	stopRenewing := d.keepHidden(q, member, detail.IDs, held)
	res, body := d.invoke(q, messages)
	stopRenewing()
	if d.batches.Err() != nil {
		run.finish(Result{Outcome: OutcomeUnavailable, Reason: "the server stopped before the function finished"}, detail)
		return false
	}
	acks, res, ignored := decide(res, body, detail.IDs)
	if ignored > 0 {
		d.log.WithFields(logrus.Fields{"queue": q.Name, "ignored": ignored}).
			Warn("queue handlers: the function named ids that are not in the batch")
	}
	unsettled, err := d.settle(q.Name, member, acks, held)
	if err != nil {
		run.finish(Result{Outcome: OutcomeError, Reason: settleReason(err)}, detail)
		return false
	}
	d.count(q.Name, detail, acks, unsettled)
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
	body, err := json.Marshal(struct {
		Queue    string    `json:"queue"`
		Messages []Message `json:"messages"`
	}{q.Name, messages})
	if err != nil {
		return Result{Outcome: OutcomeError, Reason: "encoding the messages: " + err.Error()}, nil
	}
	return d.invoker.InvokeBatch(d.batches, BatchCall{
		Job: queueJobPrefix + q.Name, Function: q.Handler.Function,
		Timeout: time.Duration(q.Handler.Timeout) * time.Millisecond, Body: body,
	})
}

// keepHidden renews the batch at half of the queue's visibility until the returned func is called.
func (d *dispatcher) keepHidden(q Queue, member string, ids []string, held *hidden) func() {
	renewals := make([]Ack, len(ids))
	for i, id := range ids {
		renewals[i] = Ack{ID: id, Kind: kindRenew}
	}
	ctx, cancel := context.WithCancel(d.batches)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(max(q.Visibility/2, time.Millisecond))
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				d.renew(ctx, q, member, renewals, held)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (d *dispatcher) renew(ctx context.Context, q Queue, member string, renewals []Ack, held *hidden) {
	at := d.now()
	lapsed, err := d.store.Settle(ctx, q.Name, member, renewals)
	switch {
	case ctx.Err() != nil:
	case err != nil:
		d.log.WithError(err).WithField("queue", q.Name).Warn("queue handlers: could not renew a batch")
	default:
		if len(lapsed) > 0 {
			d.log.WithFields(logrus.Fields{"queue": q.Name, "lapsed": len(lapsed)}).
				Warn("queue handlers: some messages are no longer held")
		}
		held.extend(at.Add(q.Visibility))
	}
}

// settle applies the acks, trying again while the messages are still held. An after or a reason the
// database refuses as data would lose every ack with it, so the afters are dropped and backoff applies.
func (d *dispatcher) settle(queue, member string, acks []Ack, held *hidden) ([]Unsettled, error) {
	for attempt := 0; ; {
		ctx, cancel := context.WithTimeout(d.batches, queueCallTimeout)
		unsettled, err := d.store.Settle(ctx, queue, member, acks)
		cancel()
		if err == nil {
			return unsettled, nil
		}
		if isDataError(err) && dropAfters(acks) {
			continue
		}
		if attempt >= len(d.settleDelays) || d.now().Add(d.settleDelays[attempt]).After(held.deadline()) {
			return nil, err
		}
		select {
		case <-d.batches.Done():
			return nil, err
		case <-time.After(d.settleDelays[attempt]):
		}
		attempt++
	}
}

// isDataError is Postgres's class 22: a value it could not take.
func isDataError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "22")
}

// dropAfters clears every after, and reports whether there was one.
func dropAfters(acks []Ack) bool {
	had := false
	for i := range acks {
		had = had || acks[i].After != ""
		acks[i].After = ""
	}
	return had
}

// settleReason is what history keeps of a failed settle: the SQLSTATE and never the message, which
// can quote what the function answered.
func settleReason(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return "could not settle the batch (SQLSTATE " + pgErr.Code + ")"
	}
	return "could not settle the batch"
}

// count adds up what settle applied.
func (d *dispatcher) count(queue string, detail *RunDetail, acks []Ack, unsettled []Unsettled) {
	refused := make(map[string]bool, len(unsettled))
	for _, u := range unsettled {
		refused[u.ID] = true
		d.log.WithFields(logrus.Fields{"queue": queue, "id": u.ID, "reason": u.Error}).
			Warn("queue handlers: a message could not be settled")
	}
	for _, ack := range acks {
		if refused[ack.ID] {
			continue
		}
		switch ack.Kind {
		case kindAck:
			detail.Acked++
		case kindRetry:
			detail.Retried++
		case kindDead:
			detail.Dead++
		}
	}
}

// release gives back what the member still holds when this replica stops receiving.
func (d *dispatcher) release(p *queuePass) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	if err := d.store.Release(ctx, p.queue, p.member); err != nil {
		d.log.WithError(err).WithField("queue", p.queue).Warn("queue handlers: could not release the messages held")
	}
}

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

// finish records and logs how the run came out. It never logs what was sent or answered.
func (r queueRun) finish(res Result, detail *RunDetail) {
	duration := r.d.now().Sub(r.start).Milliseconds()
	res.Detail = detail
	if st := r.d.runs(); st != nil && r.id != 0 {
		ctx, cancel := detachedContext(r.d.batches)
		defer cancel()
		if err := st.FinishRun(ctx, r.id, r.d.now(), res, duration); err != nil {
			r.d.log.WithError(err).Warn("queue handlers: could not record the end of a run")
		}
	}
	entry := r.d.log.WithFields(logrus.Fields{
		"queue": r.queue.Name, "function": r.queue.Handler.Function, "outcome": res.Outcome,
		"duration_ms": duration, "messages": len(detail.IDs),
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
