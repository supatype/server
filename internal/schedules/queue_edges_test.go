package schedules

import (
	"context"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

// faulty is a fakeQueues whose calls can be made to fail.
type faulty struct {
	*fakeQueues
	receive, renew, release error
	lapsed                  []Unsettled
	onReceive               func()
}

func (f *faulty) Receive(ctx context.Context, queue, member string, limit int) ([]Message, error) {
	out, err := f.fakeQueues.Receive(ctx, queue, member, limit)
	if f.onReceive != nil {
		f.onReceive()
	}
	if f.receive != nil {
		return nil, f.receive
	}
	return out, err
}

func (f *faulty) Settle(ctx context.Context, queue, member string, acks []Ack) ([]Unsettled, error) {
	out, err := f.fakeQueues.Settle(ctx, queue, member, acks)
	if acks[0].Kind == kindRenew {
		return f.lapsed, f.renew
	}
	return out, err
}

func (f *faulty) Release(ctx context.Context, queue, member string) error {
	_ = f.fakeQueues.Release(ctx, queue, member)
	return f.release
}

func faultyRig(t *testing.T, queues ...Queue) (*queueRig, *faulty) {
	t.Helper()
	r := newQueueRig(t, queues...)
	f := &faulty{fakeQueues: r.store}
	r.d.store = f
	return r, f
}

func (r *queueRig) said(level logrus.Level) []string {
	var out []string
	for _, e := range r.logs.AllEntries() {
		if e.Level == level {
			out = append(out, e.Message)
		}
	}
	return out
}

func TestARowsHandlerIsBoundedAndOneWithNoFunctionIsLeftOut(t *testing.T) {
	r := newQueueRig(t, Queue{Name: "bare", Handler: QueueHandler{Function: "f"}},
		Queue{Name: "big", Handler: QueueHandler{Function: "f", Batch: 500}}, Queue{Name: "none"})
	r.step()
	want := Queue{Name: "bare", Visibility: 30 * time.Second, Handler: QueueHandler{Function: "f", Batch: 10, Timeout: 30000}}
	if r.d.queues["bare"] != want || r.d.queues["big"].Handler.Batch != 100 {
		t.Errorf("queues = %+v", r.d.queues)
	}
	if _, ok := r.d.queues["none"]; ok || len(r.said(logrus.ErrorLevel)) != 1 {
		t.Errorf("the queue with no function: %v %v", ok, r.said(logrus.ErrorLevel))
	}
}

func TestAReceiveThatFailsIsSaidUnlessThePushRemovedTheQueue(t *testing.T) {
	r, f := faultyRig(t, queueNamed("email"))
	f.receive = errAway
	r.step()
	if n := len(r.said(logrus.ErrorLevel)); n != 1 {
		t.Fatalf("%d errors, want 1", n)
	}
	r.logs.Reset()
	f.onReceive = func() { r.store.set(func() { r.store.queues = nil }) }
	r.step()
	if len(r.logs.AllEntries()) != 0 || len(r.d.queues) != 0 {
		t.Errorf("a removed queue: %v, still %v", r.said(logrus.ErrorLevel), r.d.queues)
	}
}

func TestABatchThereIsNoTimeForIsReleasedWithoutCalling(t *testing.T) {
	r, f := faultyRig(t, queueNamed("email"))
	r.store.put("email", "0:1")
	f.onReceive = func() {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		r.d.stopping, r.d.drainEnds = true, time.Now()
	}
	f.release = errAway
	r.step()
	if len(r.fns.made()) != 0 || len(r.store.released) != 1 {
		t.Errorf("calls %d released %v", len(r.fns.made()), r.store.released)
	}
	if n := len(r.said(logrus.WarnLevel)); n != 1 {
		t.Errorf("a failed release: %d warnings", n)
	}
}

func TestARenewalThatFailsOrLapsesIsSaidAndTheBatchStillSettles(t *testing.T) {
	for _, c := range []struct {
		err    error
		lapsed []Unsettled
	}{{err: errAway}, {lapsed: []Unsettled{{ID: "0:1"}}}} {
		q := queueNamed("email")
		q.Visibility = 10 * time.Millisecond
		r, f := faultyRig(t, q)
		f.renew, f.lapsed = c.err, c.lapsed
		r.store.put("email", "0:1")
		block := make(chan struct{})
		r.fns.block["email-fn"] = block
		r.d.step(context.Background())
		eventually(t, "a warning about the renewal", func() bool { return len(r.said(logrus.WarnLevel)) > 0 })
		close(block)
		r.d.passes.Wait()
		if len(r.store.settles) != 1 {
			t.Errorf("%d settles", len(r.store.settles))
		}
	}
}

func TestHistoryThatCannotBeWrittenDoesNotStopTheBatch(t *testing.T) {
	for _, broken := range []*fakeRunStore{{startErr: errAway}, {finishErr: errAway}} {
		r := newQueueRig(t, queueNamed("email"))
		r.runs = broken
		r.store.put("email", "0:1")
		r.fns.result = Result{Outcome: OutcomeRejected, Status: 422}
		r.step()
		if len(r.store.settles) != 1 || r.store.settles[0][0].Kind != kindRetry || len(r.said(logrus.WarnLevel)) != 2 {
			t.Errorf("settles %+v warnings %v", r.store.settles, r.said(logrus.WarnLevel))
		}
	}
}
