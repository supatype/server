package changelog

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/supatype/server/internal/modelhooks"
)

const (
	// directCalls is the most calls a save may take and still be sent while the change log is read. One
	// that takes more is stored and sent from the queue, so nothing read after it has to wait.
	directCalls = 10
	// queueWorkers caps queued calls in flight, apart from the sender's own, so an import cannot take
	// every function slot.
	queueWorkers = 2
	// queueRetry is how long after a failure to read the queue the listener asks it again.
	queueRetry = 10 * time.Second
	// queueReport is how often the queue is counted for the status while it holds anything.
	queueReport = 10 * time.Second
	// queuePrune is how often saves finished a while ago are cleared.
	queuePrune = time.Hour
	// queueWrite bounds each small statement on the queue, so a stuck database cannot hold the reader.
	queueWrite = 5 * time.Second
	// idlePoll is how often a wait looks again at whether a lane has emptied.
	idlePoll = 200 * time.Millisecond
)

// lane is one hook: a function called for one table. Its queued saves go out one after another, and a
// later save waits behind them, so the function never gets an older row after a newer one.
type lane struct{ schema, table, function string }

// errQueueFull means a save does not fit in what the queue may hold.
var errQueueFull = errors.New("the queue of large saves is full")

// queuedSave is a save on its way into the queue.
type queuedSave struct {
	lane
	// key names the save, the same whenever it is read again.
	key       string
	commitLSN string
	operation string
	event     string
	depth     int
	view      modelhooks.HookConfigView
}

// queuedCall is the next call a lane owes.
type queuedCall struct {
	saveID int64
	part   int
	// missed is how many calls of the save in a row went unanswered before this one.
	missed int
	// unreadable says why the stored call cannot be made, and is nil for one that can.
	unreadable error
	Delivery
}

// Backlog is what the queue still owes.
type Backlog struct {
	Saves, Calls int64
	// Oldest is when the save waiting longest was stored, and zero when there is none.
	Oldest time.Time
}

// QueueStore keeps large saves until they are sent.
type QueueStore interface {
	// Lanes returns every lane with a save waiting.
	Lanes(ctx context.Context) ([]lane, error)
	// Put stores a save's calls, all of them or none. One already stored is left as it is.
	Put(ctx context.Context, save queuedSave, calls orderedCalls) error
	// Next returns the next call a lane owes, or nil when it owes none.
	Next(ctx context.Context, l lane) (*queuedCall, error)
	// Done removes a call that was made, recording how many in a row have gone unanswered.
	Done(ctx context.Context, c *queuedCall, missed int) error
	// Prune forgets saves finished a while ago that the change log, read up to lsn, is past.
	Prune(ctx context.Context, lsn string) error
	// Backlog counts what is waiting.
	Backlog(ctx context.Context) (Backlog, error)
}

// queue sends stored saves, a goroutine for each lane with something to send. It runs only while this
// replica holds the reader lock. Nil means no queue, and every save is sent as it is read.
type queue struct {
	store  QueueStore
	sender *sender
	hooks  func() map[string]modelhooks.TableHooksView
	slots  chan struct{}

	mu sync.Mutex
	// ctx is the session's, and nil between sessions.
	ctx context.Context
	wg  sync.WaitGroup
	// running holds the lanes being sent, and true for one given more since its last look.
	running map[lane]bool
	// loaded is set once the lanes left by an earlier session are known.
	loaded   bool
	askAgain time.Time
	// owed is the last count, made at counted, and pruned is when finished saves were last cleared.
	owed            Backlog
	counted, pruned time.Time
}

func newQueue(store QueueStore, s *sender, hooks func() map[string]modelhooks.TableHooksView) *queue {
	return &queue{store: store, sender: s, hooks: hooks, slots: make(chan struct{}, queueWorkers), running: map[lane]bool{}}
}

// start opens the queue for a session and returns what closes it, which waits for the calls in flight.
func (q *queue) start(ctx context.Context) (stop func()) {
	if q == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	q.mu.Lock()
	q.ctx, q.loaded, q.askAgain = ctx, false, time.Time{}
	q.mu.Unlock()
	return func() {
		cancel()
		q.wg.Wait()
	}
}

// ready reports whether the queue can be used, picking up the lanes an earlier session left the first
// time. A queue that cannot be read is asked again later, and saves are sent as they are read meanwhile.
func (q *queue) ready(ctx context.Context) bool {
	if q == nil {
		return false
	}
	if q.loaded {
		return true
	}
	if time.Now().Before(q.askAgain) {
		return false
	}
	asked, cancel := context.WithTimeout(ctx, queueWrite)
	defer cancel()
	lanes, err := q.store.Lanes(asked)
	if err != nil {
		q.unusable(err)
		return false
	}
	for _, l := range lanes {
		q.wake(l)
	}
	q.loaded = true
	return true
}

// unusable puts the queue aside for a while. Its lanes are read again after that, so a save stored by a
// write whose answer was lost is still found.
func (q *queue) unusable(err error) {
	q.loaded, q.askAgain = false, time.Now().Add(queueRetry)
	Log().WithError(err).Warn("the queue of large saves cannot be used, so they are sent as they are read and later changes wait")
}

// wake makes sure a lane is being sent.
func (q *queue) wake(l lane) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, on := q.running[l]; on {
		q.running[l] = true
		return
	}
	q.running[l] = false
	q.wg.Add(1)
	go func(ctx context.Context) {
		defer q.wg.Done()
		q.drain(ctx, l)
	}(q.ctx)
}

// busy reports whether a lane still has something to send.
func (q *queue) busy(l lane) bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	_, on := q.running[l]
	return on
}

// sending reports whether any lane has something to send.
func (q *queue) sending() bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.running) > 0
}

// waitIdle returns once a lane has nothing left to send.
func (q *queue) waitIdle(ctx context.Context, l lane) error {
	for q.busy(l) {
		if !sleep(ctx, idlePoll) {
			return ctx.Err()
		}
	}
	return nil
}

// emptied takes a lane off the running ones, unless it was given more since it last looked.
func (q *queue) emptied(l lane) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running[l] {
		q.running[l] = false
		return false
	}
	delete(q.running, l)
	return true
}

// drain sends a lane's calls one after another until it owes none or the session ends.
func (q *queue) drain(ctx context.Context, l lane) {
	for failures := 0; ctx.Err() == nil; {
		more, err := q.step(ctx, l)
		switch {
		case err != nil && ctx.Err() == nil:
			Log().WithField("table", l.table).WithField("function", l.function).WithError(err).Warn("could not read the queue of large saves; trying again")
			sleep(ctx, defaultBackoff(failures))
			failures++
		case err == nil && !more && q.emptied(l):
			return
		default:
			failures = 0
		}
	}
	q.mu.Lock()
	delete(q.running, l)
	q.mu.Unlock()
}

// step makes a lane's next call and reports whether there was one. Lanes take turns for the slots, so a
// large save does not keep another from starting.
func (q *queue) step(ctx context.Context, l lane) (bool, error) {
	select {
	case q.slots <- struct{}{}:
		defer func() { <-q.slots }()
	case <-ctx.Done():
		return false, ctx.Err()
	}
	c, err := q.store.Next(ctx, l)
	if c == nil || err != nil {
		return false, err
	}
	missed := c.missed
	if c.unreadable != nil {
		deliveryLog(c.Delivery).WithError(c.unreadable).Error("a stored after-hook call could not be read back; this part of the save was not delivered")
	} else {
		c.View.TimeoutMs = currentTimeout(q.configured(), c.Delivery)
		missed = q.sender.sendNext(ctx, c.Delivery, c.missed)
		if missed > c.missed && ctx.Err() != nil {
			// Cut short rather than unanswered, so it stays for the next reader.
			return false, ctx.Err()
		}
	}
	return true, q.finish(ctx, c, missed)
}

// finish records a call as made. It is tried until it works, because giving up would make the call
// again, and once more after the session has ended.
func (q *queue) finish(ctx context.Context, c *queuedCall, missed int) error {
	for failures := 0; ; failures++ {
		write, cancel := context.WithTimeout(context.WithoutCancel(ctx), queueWrite)
		err := q.store.Done(write, c, missed)
		cancel()
		if err == nil || ctx.Err() != nil {
			return err
		}
		deliveryLog(c.Delivery).WithError(err).Warn("could not record a sent after-hook call; trying again")
		sleep(ctx, defaultBackoff(failures))
	}
}

func (q *queue) configured() map[string]modelhooks.TableHooksView {
	if q.hooks == nil {
		return nil
	}
	return q.hooks()
}

// currentTimeout is the timeout the hook has now, or the one a stored call was kept with when it has
// none. A hook that was too slow gets the longer limit set since.
func currentTimeout(hooks map[string]modelhooks.TableHooksView, d Delivery) int {
	if ms := hooks[d.Table][d.Event].TimeoutMs; ms > 0 {
		return ms
	}
	return d.View.TimeoutMs
}

// wantsQueue reports whether a save goes through the queue: it is large, or one before it in its lane
// is still being sent and the hook did not ask to go ahead of it.
func (q *queue) wantsQueue(s *series) bool {
	return s.count() > directCalls || q.mustWait(s)
}

func (q *queue) mustWait(s *series) bool {
	return !s.group.cfg.SkipLargeSaves && q.busy(s.lane())
}

// route stores the saves that belong in the queue and returns the rest, to be sent now.
//
// A save that cannot be stored is sent now too. If others are ahead of it in its lane it waits for them
// here, which holds the change log back, as every large save did before there was a queue.
func (q *queue) route(ctx context.Context, owed []*series) ([]orderedCalls, error) {
	ready := q.ready(ctx)
	direct := make([]orderedCalls, 0, len(owed))
	for _, s := range owed {
		if ready && q.wantsQueue(s) {
			stored, err := q.put(ctx, s)
			if err != nil {
				return nil, err
			}
			if stored {
				continue
			}
		}
		if q.mustWait(s) {
			if err := q.waitIdle(ctx, s.lane()); err != nil {
				return nil, err
			}
		}
		direct = append(direct, s)
	}
	return direct, nil
}

// put stores one save and reports whether it could. An error means the session has ended.
func (q *queue) put(ctx context.Context, s *series) (bool, error) {
	err := q.store.Put(ctx, s.queued(), s)
	switch {
	case err == nil:
		q.wake(s.lane())
		return true, nil
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.Is(err, errQueueFull):
		Log().WithField("save_id", s.saveID()).Warn("the queue of large saves is full, so this one is sent as it is read and later changes wait")
	default:
		q.unusable(err)
	}
	return false, nil
}

// count is what the queue still owes, counted again every so often while it owes anything.
func (q *queue) count(ctx context.Context) Backlog {
	if q == nil || !q.loaded {
		return Backlog{}
	}
	if (!q.sending() && q.owed.Saves == 0) || time.Since(q.counted) < queueReport {
		return q.owed
	}
	q.counted = time.Now()
	asked, cancel := context.WithTimeout(ctx, queueWrite)
	defer cancel()
	owed, err := q.store.Backlog(asked)
	if err != nil {
		Log().WithError(err).Warn("could not count the queue of large saves")
		return q.owed
	}
	q.owed = owed
	return owed
}

// passed clears saves finished a while ago, once the change log is read up to lsn.
func (q *queue) passed(ctx context.Context, lsn string) {
	if q == nil || !q.loaded || time.Since(q.pruned) < queuePrune {
		return
	}
	q.pruned = time.Now()
	asked, cancel := context.WithTimeout(ctx, queueWrite)
	defer cancel()
	if err := q.store.Prune(asked, lsn); err != nil {
		Log().WithError(err).Warn("could not clear finished saves from the queue")
	}
}
