package schedules

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// fakeQueues is a queues schema in memory. A received message is gone from waiting; settle only
// records what it was asked.
type fakeQueues struct {
	mu        sync.Mutex
	queues    []Queue
	listErr   error
	waiting   map[string][]Message
	receives  map[string]int
	settles   [][]Ack
	renewals  int
	settleErr []error
	unsettled []Unsettled
	released  []string
}

func newFakeQueues(queues ...Queue) *fakeQueues {
	return &fakeQueues{queues: queues, waiting: map[string][]Message{}, receives: map[string]int{}}
}

func (f *fakeQueues) put(queue string, ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		f.waiting[queue] = append(f.waiting[queue], Message{ID: id, Attempt: 1, Message: json.RawMessage(`{"n":1}`)})
	}
}

func (f *fakeQueues) Queues(context.Context) ([]Queue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Queue(nil), f.queues...), f.listErr
}

func (f *fakeQueues) Receive(_ context.Context, queue, _ string, max int) ([]Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.receives[queue]++
	n := min(max, len(f.waiting[queue]))
	out := f.waiting[queue][:n]
	f.waiting[queue] = f.waiting[queue][n:]
	return out, nil
}

func (f *fakeQueues) Settle(_ context.Context, _, _ string, acks []Ack) ([]Unsettled, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(acks) > 0 && acks[0].Kind == kindRenew {
		f.renewals++
		return nil, nil
	}
	f.settles = append(f.settles, append([]Ack(nil), acks...))
	if len(f.settleErr) > 0 {
		err := f.settleErr[0]
		f.settleErr = f.settleErr[1:]
		if err != nil {
			return nil, err
		}
	}
	return f.unsettled, nil
}

func (f *fakeQueues) Release(_ context.Context, queue, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, queue)
	return nil
}

func (f *fakeQueues) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// fakeFunctions answers each batch call by the function's name.
type fakeFunctions struct {
	mu     sync.Mutex
	calls  []BatchCall
	answer map[string]string
	result Result
	block  map[string]chan struct{}
	ready  error
}

func (f *fakeFunctions) Ready(string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready
}

func (f *fakeFunctions) InvokeBatch(ctx context.Context, call BatchCall) (Result, []byte) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	res, answer, block := f.result, f.answer[call.Function], f.block[call.Function]
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return Result{Outcome: OutcomeUnavailable, Reason: "cancelled"}, nil
		}
	}
	return res, []byte(answer)
}

func (f *fakeFunctions) made() []BatchCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]BatchCall(nil), f.calls...)
}

func queueNamed(name string) Queue {
	return Queue{Name: name, Visibility: time.Minute, Handler: QueueHandler{Function: name + "-fn", Batch: 2, Timeout: 5000}}
}

type queueRig struct {
	d     *dispatcher
	store *fakeQueues
	fns   *fakeFunctions
	runs  *fakeRunStore
	clock *clock
	logs  *logtest.Hook
	lead  *fakeLease
}

func newQueueRig(t *testing.T, queues ...Queue) *queueRig {
	t.Helper()
	r := &queueRig{
		store: newFakeQueues(queues...),
		fns:   &fakeFunctions{result: Result{Outcome: OutcomeOK}, answer: map[string]string{}, block: map[string]chan struct{}{}},
		runs:  &fakeRunStore{},
		clock: &clock{t: at(t, "2026-12-12T10:00:00Z")},
		lead:  &fakeLease{alive: true},
	}
	logger, hook := logtest.NewNullLogger()
	logger.SetLevel(logrus.DebugLevel)
	r.logs = hook
	r.d = newDispatcher(QueueDeps{Store: r.store, Invoker: r.fns, Grace: time.Second}, dispatcherHost{
		leading: func() bool { return r.lead.Alive(context.Background()) },
		runs:    func() RunStore { return r.runs },
		now:     r.clock.Now,
		log:     logger.WithField("component", "queues"),
	})
	r.d.settleDelays = []time.Duration{time.Millisecond, time.Millisecond}
	return r
}

// step runs one pass of the dispatcher and waits for what it started.
func (r *queueRig) step() {
	r.d.step(context.Background())
	r.d.passes.Wait()
}

// The limit is wide: a database test on a busy machine is slow, and a pass never waits for it.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

var errAway = errors.New("database is away")
