package schedules

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// handlersRig is a service that never leads, over queues.config in memory and a clock the test moves.
type handlersRig struct {
	svc   *Service
	store *countedQueues
	now   time.Time
}

type countedQueues struct {
	*fakeQueues
	reads int
}

func (c *countedQueues) Queues(ctx context.Context) ([]Queue, error) {
	c.mu.Lock()
	c.reads++
	c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.fakeQueues.Queues(ctx)
}

func newHandlersRig(t *testing.T) *handlersRig {
	t.Helper()
	queue := Queue{Name: "send_welcome", Handler: QueueHandler{Function: "send-welcome"}}
	r := &handlersRig{store: &countedQueues{fakeQueues: newFakeQueues(queue)}, now: time.Unix(1_800_000_000, 0)}
	r.svc = New(Deps{
		Leader: &fakeLeader{}, Invoker: &FunctionInvoker{},
		Now:    func() time.Time { return r.now },
		Queues: QueueDeps{Store: r.store},
	})
	return r
}

func (r *handlersRig) is(function string) bool {
	return r.svc.IsQueueHandler(context.Background(), function)
}

// Any replica knows the handlers from its first request, leader or not, and reads them once a refresh.
func TestTheHandlersAreReadOnTheFirstQuestionAndThenOnceARefresh(t *testing.T) {
	r := newHandlersRig(t)
	if !r.is("send-welcome") || r.is("ping") || r.store.reads != 1 {
		t.Fatalf("reads = %d, want the handler known after one read", r.store.reads)
	}
	r.store.queues = []Queue{{Name: "resize", Handler: QueueHandler{Function: "resize"}}}
	r.now = r.now.Add(DefaultQueueRefresh - time.Second)
	if r.is("resize") || r.store.reads != 1 {
		t.Fatalf("reads = %d, want the set kept until the refresh", r.store.reads)
	}
	r.now = r.now.Add(time.Second)
	if !r.is("resize") || r.is("send-welcome") {
		t.Errorf("the push was not followed after %s", DefaultQueueRefresh)
	}
}

func TestAFailedReadKeepsTheHandlersLastRead(t *testing.T) {
	r := newHandlersRig(t)
	r.is("send-welcome")
	r.store.listErr = errors.New("connection refused")
	r.now = r.now.Add(DefaultQueueRefresh)
	if !r.is("send-welcome") || r.is("ping") {
		t.Error("a failed read should keep the last handlers and add none")
	}
	r.is("send-welcome")
	if r.store.reads != 2 {
		t.Errorf("reads = %d, want one attempt a refresh while it fails", r.store.reads)
	}
}

// With nothing ever read there is no telling a handler from any other function, so none is refused,
// and the read is tried again soon.
func TestBeforeAReadSucceedsNoFunctionIsAHandlerAndItIsTriedAgainSoon(t *testing.T) {
	r := newHandlersRig(t)
	r.store.listErr = errors.New("permission denied for schema queues")
	if r.is("send-welcome") || r.is("ping") {
		t.Fatal("nothing has been read, so nothing is known to be a handler")
	}
	r.store.listErr = nil
	r.now = r.now.Add(handlerRetry)
	if !r.is("send-welcome") {
		t.Errorf("the read was not tried again after %s", handlerRetry)
	}
}

// A caller that hangs up does not stop the read the next caller relies on.
func TestACancelledCallerDoesNotFailTheRead(t *testing.T) {
	r := newHandlersRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !r.svc.IsQueueHandler(ctx, "send-welcome") {
		t.Error("the read followed the caller's context")
	}
}

func TestConcurrentQuestionsShareOneRead(t *testing.T) {
	r := newHandlersRig(t)
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !r.is("send-welcome") {
				t.Error("a caller was answered before the first read")
			}
		}()
	}
	wg.Wait()
	if r.store.reads != 1 {
		t.Errorf("reads = %d, want one", r.store.reads)
	}
}

// Where nothing works the queues, no function is a handler.
func TestAServerThatWorksNoQueuesHasNoHandlers(t *testing.T) {
	var none *Service
	off := New(Deps{Off: "no database", Queues: QueueDeps{Store: newFakeQueues(Queue{Handler: QueueHandler{Function: "a"}})}})
	noStore := New(Deps{Leader: &fakeLeader{}, Invoker: &FunctionInvoker{}})
	for name, svc := range map[string]*Service{"nil": none, "off": off, "no store": noStore} {
		if svc.IsQueueHandler(context.Background(), "a") {
			t.Errorf("%s: answered that a is a handler", name)
		}
	}
}
