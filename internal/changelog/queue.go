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
	// queueWorkers caps the hooks being sent queued saves at once, apart from the sender's own calls, so
	// an import cannot take every function slot. Hooks that are not answering have as many again between
	// them, so they cannot keep the others waiting through their timeouts.
	queueWorkers = 2
	// sideBySide is how many small saves waiting behind a large one go out at once when their turn comes,
	// the same as when they are read from the change log. One at a time, a busy table might never catch up.
	sideBySide = 8
	// queuePatience is how long a queue that cannot be read or written may hold anything up. Past it the
	// saves that follow are sent as they are read, which is better than no hook being called at all.
	queuePatience = time.Minute
	// queueRetry is how long after giving up on the queue the listener asks it again.
	queueRetry = 10 * time.Second
	// queueReport is how often the queue is counted for the status while it holds anything.
	queueReport = 10 * time.Second
	// queuePrune is how often saves finished a while ago are cleared.
	queuePrune = time.Hour
	// queueWrite and queueRead bound each statement on the queue, so a stuck database holds nothing.
	queueWrite = 5 * time.Second
	queueRead  = 15 * time.Second
	// idlePoll is how often a wait looks again at whether a lane has emptied, and roomPoll how often a
	// small save asks a full queue for room.
	idlePoll = 200 * time.Millisecond
	roomPoll = time.Second
)

// lane is one hook: a function called for one table. Its queued saves go out one after another, and a
// later save waits behind them, so the function never gets an older row after a newer one.
type lane struct{ schema, table, function string }

// table is a table of the project's.
type table struct{ schema, name string }

// place is where a save is among those of its table: where it committed in the change log, and which of
// its transaction's kinds of write to the table it is.
type place struct {
	lsn  uint64
	kind int
}

func (p place) before(other place) bool {
	return p.lsn < other.lsn || (p.lsn == other.lsn && p.kind < other.kind)
}

var (
	// errQueueFull means a save does not fit in what the queue may hold.
	errQueueFull = errors.New("the queue of large saves is full")
	// errNoQueue means this database has no queue that can be written, and waiting will not bring one.
	errNoQueue = errors.New("the queue of large saves cannot be written")
	// errUnsure means a save may or may not have been stored.
	errUnsure = errors.New("storing a large save was cut off, so the change log is read again")
)

// laneState is what an earlier session left of a lane.
type laneState struct {
	lane
	waiting bool
	// stored is the newest save stored for it.
	stored place
}

// of is the table the lane is for.
func (l lane) of() table { return table{l.schema, l.table} }

// queuedSave is a save on its way into the queue.
type queuedSave struct {
	lane
	// key names the save, the same whenever it is read again.
	key       string
	commitLSN string
	// kind is the save's place.kind.
	kind      int
	operation string
	event     string
	depth     int
	view      modelhooks.HookConfigView
}

// queuedCall is the next call a lane owes.
type queuedCall struct {
	saveID int64
	// key is the save's. A database restored from a backup can give another save the same id.
	key  string
	part int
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
	// Lanes returns every lane with a save stored, sent or not.
	Lanes(ctx context.Context) ([]laneState, error)
	// Put stores a save's calls, all of them or none. One already stored is left as it is.
	Put(ctx context.Context, save queuedSave, calls orderedCalls) error
	// Next returns the calls a lane may make now: the next one of a large save, or the next one of each
	// of a run of small ones. None means it owes none.
	Next(ctx context.Context, l lane) ([]*queuedCall, error)
	// Done removes a call that was made, recording how many in a row have gone unanswered.
	Done(ctx context.Context, c *queuedCall, missed int) error
	// Prune forgets saves finished a while ago that the change log, read up to lsn, is past.
	Prune(ctx context.Context, lsn string) error
	// Backlog counts what is waiting.
	Backlog(ctx context.Context) (Backlog, error)
}

// sentCall is a call that was made, and how many in a row had gone unanswered after it.
type sentCall struct {
	*queuedCall
	after int
}

// queue sends stored saves, a goroutine for each lane with something to send. It runs only while this
// replica holds the reader lock. Nil means no queue, and every save is sent as it is read.
type queue struct {
	store  QueueStore
	sender *sender
	hooks  func() map[string]modelhooks.TableHooksView
	// slots are for lanes whose hook answers, and slow for those whose last call went unanswered.
	slots, slow chan struct{}
	// patience is queuePatience. A test shortens it.
	patience time.Duration

	mu sync.Mutex
	// ctx is the session's, and nil between sessions.
	ctx context.Context
	wg  sync.WaitGroup
	// running holds the lanes being sent, and true for one given more since its last look.
	running map[lane]bool
	// unrecorded is the calls that were made and could not yet be recorded, so they are not made again.
	unrecorded map[lane][]sentCall
	// lost is why a lane was given up on, until the reader has seen it.
	lost error

	// The rest is the reader's alone.
	//
	// loaded is set once the lanes left by an earlier session are known, and until then the reader
	// waits for them up to holdUntil.
	loaded              bool
	askAgain, holdUntil time.Time
	// stored is the newest save stored for each table, as of when the lanes were read and since.
	stored map[table]place
	// owed is the last count, made at counted, and pruned is when finished saves were last cleared.
	owed            Backlog
	counted, pruned time.Time
}

func newQueue(store QueueStore, s *sender, hooks func() map[string]modelhooks.TableHooksView) *queue {
	return &queue{
		store: store, sender: s, hooks: hooks, patience: queuePatience,
		slots: make(chan struct{}, queueWorkers), slow: make(chan struct{}, queueWorkers),
		running: map[lane]bool{}, unrecorded: map[lane][]sentCall{}, stored: map[table]place{},
	}
}

// start opens the queue for a session and returns what closes it, which waits for the calls in flight.
func (q *queue) start(ctx context.Context) (stop func()) {
	if q == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	q.mu.Lock()
	q.ctx, q.lost = ctx, nil
	q.mu.Unlock()
	q.loaded, q.askAgain, q.holdUntil = false, time.Time{}, time.Now().Add(q.patience)
	q.owed, q.counted = Backlog{}, time.Time{}
	return func() {
		cancel()
		q.wg.Wait()
	}
}

// ready reports whether the queue can be used, picking up the lanes an earlier session left the first
// time. A queue that cannot be read is asked again later.
func (q *queue) ready(ctx context.Context) bool {
	if q == nil {
		return false
	}
	if err := q.takeLost(); err != nil {
		q.unusable(err)
	}
	if q.loaded {
		return true
	}
	if time.Now().Before(q.askAgain) {
		return false
	}
	asked, cancel := context.WithTimeout(ctx, queueRead)
	defer cancel()
	lanes, err := q.store.Lanes(asked)
	if err != nil {
		q.unread(err)
		return false
	}
	// What is remembered is dropped: the database may have been restored to an earlier moment since, and
	// then the change log counts from there again.
	q.stored = map[table]place{}
	for _, l := range lanes {
		if t := l.of(); q.stored[t].before(l.stored) {
			q.stored[t] = l.stored
		}
		if l.waiting {
			q.wake(l.lane)
		}
	}
	q.loaded, q.holdUntil = true, time.Time{}
	return true
}

// unread puts the queue aside after its lanes could not be read. For a while the reader waits, because
// a save from an earlier session may be stored that the next ones must not go ahead of.
func (q *queue) unread(err error) {
	if errors.Is(err, errNoQueue) {
		q.holdUntil = time.Time{}
	}
	if q.holding() {
		q.askAgain = time.Now().Add(roomPoll)
		Log().WithError(err).Warn("the queue of large saves cannot be read yet, so nothing is sent until it can")
		return
	}
	q.unusable(err)
}

// holding reports whether the reader should wait for the queue rather than go on without it.
func (q *queue) holding() bool {
	return q != nil && !q.loaded && time.Now().Before(q.holdUntil)
}

// unusable puts the queue aside for a while. Its lanes are read again after that, so what is stored is
// sent once it can be.
func (q *queue) unusable(err error) {
	q.loaded, q.askAgain, q.holdUntil = false, time.Now().Add(queueRetry), time.Time{}
	Log().WithError(err).Error("the queue of large saves cannot be used, so they are sent as they are read and later changes wait")
}

// takeLost returns why a lane was given up on since the last call, if one was.
func (q *queue) takeLost() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	err := q.lost
	q.lost = nil
	return err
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

// drain sends a lane's calls until it owes none or the session ends. It gives up when the queue has
// failed for longer than anything should be held up.
func (q *queue) drain(ctx context.Context, l lane) {
	var failing time.Time
	failures, missed := 0, 0
	for ctx.Err() == nil {
		more, err := q.turn(ctx, l, &missed)
		switch {
		case ctx.Err() != nil:
		case err != nil:
			if failures == 0 {
				failing = time.Now()
			}
			if time.Since(failing) >= q.patience {
				q.leave(l, err)
				return
			}
			Log().WithField("table", l.table).WithField("function", l.function).WithError(err).Warn("could not work through the queue of large saves; trying again")
			sleep(ctx, defaultBackoff(failures))
			failures++
		case !more && q.emptied(l):
			return
		default:
			failures = 0
		}
	}
	q.leave(l, nil)
}

// leave takes a lane off the running ones with calls still to make, and says why if it was given up on.
func (q *queue) leave(l lane, lost error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.running, l)
	if lost != nil {
		q.lost = lost
	}
}

// turn makes the calls a lane may make now and reports whether there were any. Lanes take turns for the
// slots, so a large save does not keep another from starting. missed is how many calls of the lane in a
// row have gone unanswered.
func (q *queue) turn(ctx context.Context, l lane, missed *int) (bool, error) {
	slots := q.slots
	if *missed > 0 {
		slots = q.slow
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return false, ctx.Err()
	}
	if err := q.record(ctx, l, nil); err != nil {
		return false, err
	}
	asked, cancel := context.WithTimeout(ctx, queueRead)
	calls, err := q.store.Next(asked, l)
	cancel()
	if err != nil || len(calls) == 0 {
		return false, err
	}
	sent, unkept := q.make(ctx, calls)
	*missed = 0
	for _, c := range sent {
		*missed = max(*missed, c.after)
	}
	return true, errors.Join(unkept, q.record(ctx, l, sent))
}

// errUnkept means a call went unanswered and could not be kept as a dead letter. It stays in the queue.
var errUnkept = errors.New("a call that was not answered could not be kept as a dead letter")

// make makes calls side by side and returns the ones that are finished with. One cut short by the end
// of the session is not, and nor is one that could be neither delivered nor kept.
func (q *queue) make(ctx context.Context, calls []*queuedCall) ([]sentCall, error) {
	after, settled := make([]int, len(calls)), make([]bool, len(calls))
	hooks := q.configured()
	var wg sync.WaitGroup
	for i, c := range calls {
		wg.Go(func() {
			if c.unreadable != nil {
				deliveryLog(c.Delivery).WithError(c.unreadable).Error("a stored after-hook call could not be read back; this part of the save was not delivered")
				after[i], settled[i] = c.missed, true
				return
			}
			after[i], settled[i] = q.sender.sendNext(ctx, asConfigured(hooks, c.Delivery), c.missed)
		})
	}
	wg.Wait()
	var sent []sentCall
	for i, c := range calls {
		if settled[i] {
			sent = append(sent, sentCall{queuedCall: c, after: after[i]})
		}
	}
	if len(sent) < len(calls) && ctx.Err() == nil {
		return sent, errUnkept
	}
	return sent, ctx.Err()
}

// record marks calls as made, with any of the lane's that could not be marked before. What cannot be
// marked now is remembered, because making a call again is worse than marking it late. It is tried even
// after the session has ended.
func (q *queue) record(ctx context.Context, l lane, sent []sentCall) error {
	q.mu.Lock()
	sent = append(q.unrecorded[l], sent...)
	delete(q.unrecorded, l)
	q.mu.Unlock()
	for i, c := range sent {
		write, cancel := context.WithTimeout(context.WithoutCancel(ctx), queueWrite)
		err := q.store.Done(write, c.queuedCall, c.after)
		cancel()
		if err != nil {
			q.mu.Lock()
			q.unrecorded[l] = sent[i:]
			q.mu.Unlock()
			return err
		}
	}
	return nil
}

func (q *queue) configured() map[string]modelhooks.TableHooksView {
	if q.hooks == nil {
		return nil
	}
	return q.hooks()
}

// asConfigured is a stored call as the hook is set up now: with the longer timeout set since for one that
// was too slow, and to the function the hook has been pointed at since, once none of the table's hooks is
// the one it was stored with. A hook that is gone from the manifest keeps its function.
func asConfigured(hooks map[string]modelhooks.TableHooksView, d Delivery) Delivery {
	now := hooks[d.Table][d.Event]
	if now.Function != "" && !names(hooks[d.Table], d.Function) {
		d.Function = now.Function
	}
	d.View.TimeoutMs = currentTimeout(hooks, d)
	return d
}

// currentTimeout is the timeout the hook has now, or the one a stored call was kept with when it has
// none.
func currentTimeout(hooks map[string]modelhooks.TableHooksView, d Delivery) int {
	if ms := hooks[d.Table][d.Event].TimeoutMs; ms > 0 {
		return ms
	}
	return d.View.TimeoutMs
}

// laneOf is the lane a save goes in: its hook's own, or the lane of a function the table's hooks no longer
// name, while that is being sent. What such a lane holds goes to the function named now, so a save for
// that function belongs behind it.
func (q *queue) laneOf(s *series) lane {
	own := s.lane()
	if q == nil || q.busy(own) {
		return own
	}
	hooks := q.configured()
	q.mu.Lock()
	defer q.mu.Unlock()
	for l := range q.running {
		if l.schema == own.schema && l.table == own.table && !names(hooks[l.table], l.function) {
			return l
		}
	}
	return own
}

// names reports whether any of a table's hooks is the function.
func names(hooks modelhooks.TableHooksView, function string) bool {
	for _, h := range hooks {
		if h.Function == function {
			return true
		}
	}
	return false
}

// mustWait reports whether a save has to go behind one still being sent.
func (q *queue) mustWait(s *series) bool {
	return !s.group.cfg.SkipLargeSaves && q.busy(q.laneOf(s))
}

// dealtWith reports whether a save, read again, was sent or stored before. Whatever is ahead of a save
// of the same table has been sent or stored by the time the save is stored, whichever function it is
// for, so that holds of everything up to the newest one stored.
func (q *queue) dealtWith(s *series) bool {
	at := s.place()
	return at.lsn > 0 && !q.stored[s.table()].before(at)
}

// routing is one batch on its way through the queue.
type routing struct {
	*queue
	// direct is what is left to send now, and held the tables it holds saves of.
	direct []orderedCalls
	held   map[table]bool
}

// route stores the saves that belong in the queue, sends those that must go before them, and returns
// the rest, to be sent now.
func (q *queue) route(ctx context.Context, owed []*series) ([]orderedCalls, error) {
	// Asked even when nothing is owed, so what an earlier session left is picked up.
	q.ready(ctx)
	r := &routing{queue: q, direct: make([]orderedCalls, 0, len(owed)), held: map[table]bool{}}
	for _, s := range owed {
		done, err := r.putOrWait(ctx, s)
		if err != nil {
			return nil, err
		}
		if !done {
			r.direct, r.held[s.table()] = append(r.direct, s), true
		}
	}
	return r.direct, nil
}

// putOrWait stores a save that is large, or behind one that is still being sent, and reports whether
// there is nothing more to do for it. Any other, and one there is no room for, is the caller's to send.
// While the queue cannot be used the save waits for the lane to empty, or for the queue to work again.
func (r *routing) putOrWait(ctx context.Context, s *series) (done bool, err error) {
	for {
		ready := r.ready(ctx)
		if ready && r.dealtWith(s) {
			return true, nil
		}
		if ready && (s.count() > directCalls || r.mustWait(s)) {
			if err := r.sendAhead(ctx, s); err != nil {
				return false, err
			}
			if done, err = r.put(ctx, s); done || err != nil {
				return done, err
			}
			if r.loaded {
				return false, r.waitIdle(ctx, s)
			}
		}
		if !r.mustWait(s) {
			return false, nil
		}
		if !sleep(ctx, idlePoll) {
			return false, ctx.Err()
		}
	}
}

// sendAhead sends what is held when any of it is of the same table as a save about to be stored.
func (r *routing) sendAhead(ctx context.Context, s *series) error {
	if !r.held[s.table()] {
		return nil
	}
	if err := r.sender.sendAll(ctx, r.direct); err != nil {
		return err
	}
	r.direct, r.held = nil, map[table]bool{}
	return nil
}

// waitIdle returns once nothing is left to send ahead of a save.
func (q *queue) waitIdle(ctx context.Context, s *series) error {
	for q.mustWait(s) {
		if !sleep(ctx, idlePoll) {
			return ctx.Err()
		}
	}
	return nil
}

// put stores one save and reports whether it could. A small save waits for room behind the one it
// follows. An error means the batch has to be read again.
func (q *queue) put(ctx context.Context, s *series) (bool, error) {
	save := s.queued()
	save.lane = q.laneOf(s)
	err := q.store.Put(ctx, save, s)
	for errors.Is(err, errQueueFull) && s.count() <= directCalls && q.mustWait(s) && sleep(ctx, roomPoll) {
		save.lane = q.laneOf(s)
		err = q.store.Put(ctx, save, s)
	}
	switch {
	case err == nil:
		q.stored[s.table()] = s.place()
		q.wake(save.lane)
		return true, nil
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.Is(err, errUnsure):
		return false, err
	case errors.Is(err, errQueueFull):
		Log().WithField("save_id", s.saveID()).Warn("the queue of large saves is full, so this one is sent as it is read and later changes wait")
	default:
		q.unusable(err)
	}
	return false, nil
}

// count is what the queue still owes, counted again every so often while it owes anything.
func (q *queue) count(ctx context.Context) Backlog {
	if q == nil {
		return Backlog{}
	}
	if !q.loaded {
		return q.owed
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
