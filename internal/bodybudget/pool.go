package bodybudget

import (
	"context"
	"slices"
	"sync"
	"time"
)

// A pool hands out one kind of memory. What does not fit waits: turns go round the users who have something
// waiting, first come first served within a user, and small bodies wait apart from large ones, so they are
// never behind them.

// Shares are the sizes of a pool, in bytes: all of it, the most one project's users may hold, and the most
// one user may.
type Shares struct{ Size, PerProject, PerUser int64 }

// Reason is why there is no room.
type Reason int

const (
	// NoRoom: others hold it.
	NoRoom Reason = iota
	// OwnShare: the user's own bodies are all that one user may hold.
	OwnShare
	// LineFull: as many are waiting as may.
	LineFull
	// Abandoned: the caller left while it waited.
	Abandoned
)

// Refusal says why a request got no room, and the number that decided it: bytes, or for LineFull how many
// may wait.
type Refusal struct {
	Reason Reason
	Limit  int64
}

// holder is a user of a project, or the project itself when user is empty, or everybody.
type holder struct {
	project, user string
	everybody     bool
}

var everybody = holder{everybody: true}

// use is what a holder's holds weigh: all of them, and those of the bodies that are not small.
type use struct{ all, large int64 }

// fits reports whether n more bytes keep the holder within limit, of which large bodies may not use the last
// part.
func (u use) fits(n int64, large bool, limit int64) bool {
	return u.all+n <= limit && (!large || u.large+n <= limit-limit/smallPart)
}

// hold is so many bytes of a pool, held or asked for.
type hold struct {
	user, project holder
	bytes         int64
	large         bool
}

// waiterState is what became of a waiter. It is read and set under the pool's lock.
type waiterState int

const (
	inLine waiterState = iota
	hasRoom
	// pushedOut: it lost its place to a user who had none.
	pushedOut
)

type waiter struct {
	hold
	state waiterState
	// decided is closed when state is no longer inLine, whichever way it went.
	decided chan struct{}
}

func (w *waiter) decideLocked(state waiterState) {
	w.state = state
	close(w.decided)
}

// line is where holds of one size wait. turns are the users with one waiting, the next to be served first.
type line struct {
	turns   []*userLine
	waiting int
}

type userLine struct {
	user    holder
	waiters []*waiter
}

type pool struct {
	Shares
	// maxWaiting is how many may wait in one line, and maxOfProject how many of one project's.
	maxWaiting, maxOfProject int

	mu sync.Mutex
	// held is what each user, each project and everybody together hold. Only those with something are in it.
	held         map[holder]use
	small, large line
}

func newPool(s Shares, l Limits) *pool {
	return &pool{Shares: s, maxWaiting: l.MaxWaiting, maxOfProject: l.MaxWaitingOfProject, held: map[holder]use{}}
}

func (p *pool) lineOf(h hold) *line {
	if h.large {
		return &p.large
	}
	return &p.small
}

// take gets h its room, waiting until the time given if it must. Nil is success, and h is then the caller's
// to give back.
func (p *pool) take(ctx context.Context, h hold, until time.Time) *Refusal {
	w, atOnce, ref := p.join(h)
	if atOnce || ref != nil {
		return ref
	}
	holdBack(ctx)
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	select {
	case <-w.decided:
	case <-timer.C:
	case <-ctx.Done():
	}
	ref = p.settle(w)
	if ctx.Err() == nil {
		return ref
	}
	if ref == nil {
		p.give(h)
	}
	return &Refusal{Reason: Abandoned}
}

// join puts h in its line and serves whoever can be. atOnce is true when that was h.
func (p *pool) join(h hold) (w *waiter, atOnce bool, ref *Refusal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.lineOf(h)
	w = &waiter{hold: h, decided: make(chan struct{})}
	i := slices.IndexFunc(l.turns, func(u *userLine) bool { return u.user == h.user })
	if i < 0 {
		i = len(l.turns)
		l.turns = append(l.turns, &userLine{user: h.user})
	}
	l.turns[i].waiters = append(l.turns[i].waiters, w)
	l.waiting++
	p.serveLocked()
	if w.state == hasRoom {
		return w, true, nil
	}
	if crowd, most := p.crowdLocked(l, w); crowd != nil && !p.makeRoomLocked(l, w, crowd) {
		l.removeLocked(w)
		return nil, false, &Refusal{Reason: LineFull, Limit: int64(most)}
	}
	return w, false, nil
}

// crowdLocked is the users who leave no place for w, and how many places they may take: those of its project,
// or all. Nil means there is a place.
func (p *pool) crowdLocked(l *line, w *waiter) (crowd []*userLine, most int) {
	var ofProject []*userLine
	waiting := 0
	for _, u := range l.turns {
		if u.user.project == w.user.project {
			ofProject = append(ofProject, u)
			waiting += len(u.waiters)
		}
	}
	switch {
	case waiting > p.maxOfProject:
		return ofProject, p.maxOfProject
	case l.waiting > p.maxWaiting:
		return l.turns, p.maxWaiting
	}
	return nil, 0
}

// makeRoomLocked finds a place in a full line for the first body of a user who has nothing else: the newest
// one of whoever in the crowd has the most waiting gives up its own.
func (p *pool) makeRoomLocked(l *line, w *waiter, crowd []*userLine) bool {
	most := slices.MaxFunc(crowd, func(a, b *userLine) int { return len(a.waiters) - len(b.waiters) })
	mine := slices.IndexFunc(l.turns, func(u *userLine) bool { return u.user == w.user })
	if p.held[w.user] != (use{}) || len(l.turns[mine].waiters) > 1 || len(most.waiters) < 2 {
		return false
	}
	last := most.waiters[len(most.waiters)-1]
	l.removeLocked(last)
	last.decideLocked(pushedOut)
	return true
}

// settle ends w's wait. It is nil when w has its room.
func (p *pool) settle(w *waiter) *Refusal {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch w.state {
	case hasRoom:
		return nil
	case pushedOut:
		return &Refusal{Reason: LineFull, Limit: int64(p.maxWaiting)}
	}
	limit, _ := p.roomLocked(w.hold)
	p.lineOf(w.hold).removeLocked(w)
	p.serveLocked() // what was behind it may fit
	if limit == userLimit {
		return &Refusal{Reason: OwnShare, Limit: p.PerUser}
	}
	if limit == projectLimit {
		return &Refusal{Reason: NoRoom, Limit: p.PerProject}
	}
	return &Refusal{Reason: NoRoom, Limit: p.Size}
}

// limitKind is which limit a hold ran into.
type limitKind int

const (
	wholeLimit limitKind = iota
	projectLimit
	userLimit
)

// roomLocked reports whether h fits, and the limit it runs into when it does not.
func (p *pool) roomLocked(h hold) (limitKind, bool) {
	switch {
	case p.held[h.user].all+h.bytes > p.PerUser:
		return userLimit, false
	case !p.held[h.project].fits(h.bytes, h.large, p.PerProject):
		return projectLimit, false
	}
	return wholeLimit, p.held[everybody].fits(h.bytes, h.large, p.Size)
}

func (p *pool) serveLocked() {
	p.serveLineLocked(&p.small)
	p.serveLineLocked(&p.large)
}

// serveLineLocked gives room to the next users in turn, each of whom then goes to the back. One held up by
// what all or its project's users hold is not overtaken by others who need the same room, or a stream of
// smaller bodies would keep it waiting; one held up by its own share is.
func (p *pool) serveLineLocked(l *line) {
	held := map[holder]bool{}
	for i := 0; i < len(l.turns); {
		u := l.turns[i]
		w := u.waiters[0]
		limit, fits := p.roomLocked(w.hold)
		switch {
		case held[w.project] || (!fits && limit == userLimit):
			i++
		case fits:
			l.turns = slices.Delete(l.turns, i, i+1)
			if u.waiters = slices.Delete(u.waiters, 0, 1); len(u.waiters) > 0 {
				l.turns = append(l.turns, u)
			}
			l.waiting--
			p.addLocked(w.hold, w.bytes)
			w.decideLocked(hasRoom)
		case limit == projectLimit:
			held[w.project] = true
			i++
		default:
			return
		}
	}
}

func (l *line) removeLocked(w *waiter) {
	i := slices.IndexFunc(l.turns, func(u *userLine) bool { return u.user == w.user })
	u := l.turns[i]
	u.waiters = slices.DeleteFunc(u.waiters, func(other *waiter) bool { return other == w })
	l.waiting--
	if len(u.waiters) == 0 {
		l.turns = slices.Delete(l.turns, i, i+1)
	}
}

// addLocked counts n more bytes, or fewer, for h's holders.
func (p *pool) addLocked(h hold, n int64) {
	for _, who := range []holder{h.user, h.project, everybody} {
		u := p.held[who]
		u.all += n
		if h.large {
			u.large += n
		}
		if p.held[who] = u; u == (use{}) {
			delete(p.held, who)
		}
	}
}

// give returns h, and hands its room to who waits for it.
func (p *pool) give(h hold) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addLocked(h, -h.bytes)
	p.serveLocked()
}

// shrink makes h the smaller hold it turned out to be.
func (p *pool) shrink(h, to hold) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addLocked(h, -h.bytes)
	p.addLocked(to, to.bytes)
	p.serveLocked()
}
