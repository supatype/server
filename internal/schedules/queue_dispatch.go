package schedules

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/uuid"
	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/utilities"
)

// DefaultQueueRefresh is how often queues.config is read, so a push is followed without a restart.
const DefaultQueueRefresh = 10 * time.Second

// queueCallTimeout bounds one statement against the queues schema.
const queueCallTimeout = 10 * time.Second

const (
	listenRetryMin = time.Second
	listenRetryMax = 30 * time.Second
)

// dispatcherHost is what the dispatcher borrows from the timed jobs service: its leadership, its run
// history, its clock and its log.
type dispatcherHost struct {
	leading func() bool
	runs    func() RunStore
	now     func() time.Time
	log     *logrus.Entry
}

// dispatcher works the queues that have a handler, while this replica leads.
type dispatcher struct {
	dispatcherHost
	store    QueueStore
	invoker  BatchInvoker
	notifier Notifier

	poll, refresh, grace, reconnectMin time.Duration
	settleDelays                       []time.Duration

	// batches carries everything a running batch does. It outlives the service's context by the grace.
	batches      context.Context
	abortBatches context.CancelFunc
	passes       sync.WaitGroup
	listeners    sync.WaitGroup

	// Used by the one goroutine that calls step and stop.
	lastRead time.Time
	unlisten context.CancelFunc

	mu       sync.Mutex
	stopping bool
	queues   map[string]Queue
	busy     map[string]bool
	again    map[string]bool
	reported map[string]string

	// down and doubted are what reachable keeps; drainEnds is when stopping gives up on a batch.
	down      map[string]*outage
	doubted   map[string]bool
	drainEnds time.Time

	// locks, when set, keeps another replica off a queue this one is working; held is what it has.
	locks QueueLocks
	held  map[string]bool

	// memory bounds the messages held across queues, and large is the queues that have held one past
	// the queues.send limit. receiving ends a wait for memory when this replica stops.
	memory        *byteBudget
	large         map[string]bool
	receiving     context.Context
	stopReceiving context.CancelFunc
}

func newDispatcher(deps QueueDeps, host dispatcherHost) *dispatcher {
	d := &dispatcher{
		dispatcherHost: host,
		store:          deps.Store, invoker: deps.Invoker, notifier: deps.Notifier,
		poll: orDefault(deps.Poll, DefaultTick), refresh: orDefault(deps.Refresh, DefaultQueueRefresh),
		grace: orDefault(deps.Grace, utilities.ShutdownGrace), reconnectMin: listenRetryMin,
		settleDelays: []time.Duration{200 * time.Millisecond, time.Second, 3 * time.Second},
		queues:       map[string]Queue{}, busy: map[string]bool{}, again: map[string]bool{},
		reported: map[string]string{}, down: map[string]*outage{}, doubted: map[string]bool{},
		locks: deps.Locks, held: map[string]bool{}, large: map[string]bool{},
		memory: newByteBudget(queueBudget(deps.MemoryBytes)),
	}
	// stop calls it, once the grace has passed or every batch has finished.
	d.batches, d.abortBatches = context.WithCancel(context.Background())    // #nosec G118 -- cancelled by stop
	d.receiving, d.stopReceiving = context.WithCancel(context.Background()) // #nosec G118 -- cancelled by stop
	return d
}

func orDefault(v, fallback time.Duration) time.Duration {
	if v <= 0 {
		return fallback
	}
	return v
}

// run looks at the queues on every poll until ctx ends, then stops.
func (d *dispatcher) run(ctx context.Context) {
	tick := time.NewTicker(d.poll)
	defer tick.Stop()
	for ctx.Err() == nil {
		d.step(ctx)
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	d.stop()
}

// step is one pass: follow the config, keep the listener, and wake every queue, since a message that
// comes back after a backoff or a lapsed visibility notifies nobody.
func (d *dispatcher) step(ctx context.Context) {
	if !d.leading() {
		d.forget()
		d.unclaimIdle()
		return
	}
	if d.lastRead.IsZero() || d.now().Sub(d.lastRead) >= d.refresh {
		d.lastRead = d.now()
		d.read(ctx)
	}
	d.listen(ctx)
	d.wakeAll()
}

// stop ends receiving, gives running batches the grace to finish, and waits for them.
func (d *dispatcher) stop() {
	d.mu.Lock()
	d.stopping = true
	d.drainEnds = time.Now().Add(d.grace)
	d.mu.Unlock()
	d.stopListening()
	d.stopReceiving()
	d.unclaimIdle()
	abort := time.AfterFunc(d.grace, d.abortBatches)
	defer d.abortBatches()
	defer abort.Stop()
	d.passes.Wait()
	d.listeners.Wait()
	if d.locks != nil {
		ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
		defer cancel()
		d.locks.Close(ctx)
	}
}

// forget drops what was read, for a replica that does not lead.
func (d *dispatcher) forget() {
	d.stopListening()
	d.lastRead = time.Time{}
	d.mu.Lock()
	defer d.mu.Unlock()
	clear(d.queues)
	clear(d.down)
	clear(d.doubted)
}

// read replaces the queues with what queues.config says now. A read that fails keeps the last one.
func (d *dispatcher) read(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, queueCallTimeout)
	defer cancel()
	queues, err := d.store.Queues(ctx)
	if err != nil {
		d.reportOnce("", "could not read queues.config", err)
		return
	}
	next := make(map[string]Queue, len(queues))
	for _, q := range queues {
		if q.Unreadable || q.Handler.Function == "" {
			d.reportOnce(q.Name, "the handler cannot be read or names no function, so the queue is left out", nil)
			continue
		}
		next[q.Name] = bounded(q)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queues = next
}

// bounded fills in and limits what a row says about its handler.
func bounded(q Queue) Queue {
	if q.Handler.Batch <= 0 {
		q.Handler.Batch = defaultBatch
	}
	q.Handler.Batch = min(q.Handler.Batch, maxBatch)
	if q.Handler.Timeout <= 0 {
		q.Handler.Timeout = defaultTimeoutMs
	}
	q.Visibility = orDefault(q.Visibility, defaultVisibility)
	return q
}

// reportOnce logs a queue's problem when it differs from the last one logged for it.
func (d *dispatcher) reportOnce(queue, problem string, err error) {
	full := problem
	if err != nil {
		full += ": " + err.Error()
	}
	d.mu.Lock()
	seen := d.reported[queue] == full
	d.reported[queue] = full
	d.mu.Unlock()
	if !seen {
		d.log.WithField("queue", queue).Error("queue handlers: " + full)
	}
}

func (d *dispatcher) wakeAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name := range d.queues {
		d.wakeLocked(name)
	}
}

// wakeLocked starts a queue's pass, or asks the one running to look again. The caller holds mu.
func (d *dispatcher) wakeLocked(name string) {
	if _, known := d.queues[name]; !known || d.stopping {
		return
	}
	if d.busy[name] {
		d.again[name] = true
		return
	}
	d.busy[name] = true
	d.passes.Add(1)
	go d.pass(name)
}

// pass empties one queue, one batch at a time.
func (d *dispatcher) pass(name string) {
	defer d.passes.Done()
	p := &queuePass{queue: name, member: "dispatcher-" + uuid.Must(uuid.NewV4()).String()}
	for {
		for d.batch(p) {
		}
		// Released before the lock goes, and both before the queue stops counting as busy.
		if d.halted() {
			d.handBack(p)
		}
		if !d.rerun(name) {
			break
		}
	}
}

// handBack releases what the pass still holds and gives the queue's lock back.
func (d *dispatcher) handBack(p *queuePass) {
	if p.received {
		d.release(p.queue, p.member)
		p.received = false
	}
	d.unclaim(p.queue)
}

// rerun reports whether the queue was woken during the pass, and ends the pass when it was not.
func (d *dispatcher) rerun(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.again[name] && !d.stopping {
		delete(d.again, name)
		return true
	}
	delete(d.again, name)
	delete(d.busy, name)
	return false
}

// halted reports whether this replica has to stop receiving.
func (d *dispatcher) halted() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stopping || !d.leading()
}

// active is the queue as last read, unless it is gone or nothing more may be received.
func (d *dispatcher) active(name string) (Queue, bool) {
	if d.halted() {
		return Queue{}, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	q, ok := d.queues[name]
	return q, ok
}

// listen keeps the listener running while there is a queue to wake, and not otherwise.
func (d *dispatcher) listen(ctx context.Context) {
	d.mu.Lock()
	wanted := len(d.queues) > 0
	d.mu.Unlock()
	switch {
	case !wanted:
		d.stopListening()
	case d.unlisten == nil && d.notifier != nil:
		listenCtx, cancel := context.WithCancel(ctx)
		d.unlisten = cancel
		d.listeners.Add(1)
		go d.follow(listenCtx)
	}
}

func (d *dispatcher) stopListening() {
	if d.unlisten != nil {
		d.unlisten()
		d.unlisten = nil
	}
}

// follow listens until ctx ends, opening the connection again with a growing wait. Every new session
// wakes all the queues, since what was stamped while it was down notified nobody here.
func (d *dispatcher) follow(ctx context.Context) {
	defer d.listeners.Done()
	wait := d.reconnectMin
	for ctx.Err() == nil {
		err := d.notifier.Listen(ctx, func() {
			wait = d.reconnectMin
			d.wakeAll()
		}, d.notified)
		if ctx.Err() != nil {
			return
		}
		d.log.WithError(err).Warn("queue handlers: lost the notification connection, opening it again")
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, listenRetryMax)
	}
}

// notified wakes the queue a pg_topics_stamped payload names: <schema>.<topic>, queues.<q>_q.
func (d *dispatcher) notified(payload string) {
	topic, ofQueues := strings.CutPrefix(payload, "queues.")
	name, isQueue := strings.CutSuffix(topic, "_q")
	if !ofQueues || !isQueue {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.wakeLocked(name)
}
