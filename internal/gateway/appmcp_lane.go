package gateway

import (
	"context"
	"slices"
	"sync"
	"time"
)

// A lane is one line for one scarce thing: PostgREST's connections, the transaction pool's, or the
// functions worker. So many calls run at once, the rest wait their turn, and turns go round the users who
// have a call waiting, first come first served within a user. One user's burst then costs another user at
// most the wait for the next free turn.
//
// The gateway is one process per project, so a lane's count is the project's true count.

// laneConfig is how a lane is set up.
type laneConfig struct {
	// name says what waits here, in a refusal's body.
	name string
	// size is the most calls that run at once.
	size int
	// perUser is the most one user may run at once, before a project's own lower cap.
	perUser int
	// userMax is a lower cap on one user that comes from what the lane feeds, 0 for none.
	userMax int
	// waitingPerUser is how many calls a user may have waiting on top of perUser running.
	waitingPerUser int
	// maxWaiting is the most calls that wait, over all users.
	maxWaiting int
	// maxWait is how long a call waits before it is refused.
	maxWait time.Duration
	// maxAnswer is how long a client may take over an answer while the call holds its turn.
	maxAnswer time.Duration
}

// projectCaps is what the project's own mcp_app.limits asks of a lane. Below 1 asks for nothing.
type projectCaps struct{ perUser, perProject int }

// The reasons a lane refuses a call.
const (
	laneUserFull  = "user_full"
	laneUserBusy  = "user_busy"
	laneFull      = "project_full"
	laneExpired   = "wait_expired"
	laneAbandoned = "abandoned"
)

// laneRefusal is why a call got no turn, and the number that decided it.
type laneRefusal struct {
	reason string
	limit  int
	// waited is how long the call waited in vain, for one whose wait ran out.
	waited time.Duration
}

type lane struct {
	laneConfig

	mu sync.Mutex
	// limit, userLimit and userHeld are size, the running cap of one user and the running and waiting cap
	// of one user, with the project's own caps applied.
	limit, userLimit, userHeld int
	running, waiting           int
	// users holds only those with a call running or waiting, so memory follows the calls.
	users map[string]*laneUser
	// turns are the users with a call waiting, the next to be served first.
	turns []*laneUser
}

type laneUser struct {
	sub     string
	running int
	waiting []*laneWaiter
}

// waiterState is what became of a call's place in the line.
type waiterState int

const (
	inLine waiterState = iota
	// hasTurn is a call that runs, and gives its turn back.
	hasTurn
	// pushedOut is a call that lost its place to a user who had none. It has no turn.
	pushedOut
)

// laneWaiter is one call's place. decided is closed when state is no longer inLine, whichever way it went:
// only state, read under the lane's lock, says whether the call has a turn.
type laneWaiter struct {
	user    *laneUser
	decided chan struct{}
	state   waiterState
}

// decideLocked settles w's state, once.
func (w *laneWaiter) decideLocked(state waiterState) {
	w.state = state
	close(w.decided)
}

func newLane(cfg laneConfig) *lane {
	l := &lane{laneConfig: cfg, users: map[string]*laneUser{}}
	l.applyLocked(projectCaps{})
	return l
}

func (l *lane) applyLocked(ask projectCaps) { l.limit, l.userLimit, l.userHeld = l.capsFor(ask) }

// capsFor works out the caps for what the project asks. Where there is more than one turn, one user never
// holds them all, so a user whose calls are slow cannot shut the others out.
func (c laneConfig) capsFor(ask projectCaps) (limit, userLimit, userHeld int) {
	perUser := lowered(c.perUser, ask.perUser)
	limit = lowered(c.size, ask.perProject)
	return limit, lowered(min(perUser, max(1, limit-1)), c.userMax), perUser + c.waitingPerUser
}

// lowered is n held to ask, when ask is a cap at all.
func lowered(n, ask int) int {
	if ask >= 1 {
		return min(n, ask)
	}
	return n
}

// laneTurn is a call's turn. leave gives it back, once however often it is called.
type laneTurn struct {
	lane *lane
	user *laneUser
	once sync.Once
	// waited is true when the call did not get its turn at once.
	waited bool
}

// enter takes a turn for sub, waiting for one if it must, for up to wait or the lane's own longest wait. A
// caller that goes away while it waits leaves the line at once, and one that has gone is given no turn.
func (l *lane) enter(ctx context.Context, sub string, ask projectCaps, wait time.Duration) (*laneTurn, *laneRefusal) {
	if ctx.Err() != nil {
		return nil, &laneRefusal{reason: laneAbandoned}
	}
	w, atOnce, ref := l.join(sub, ask)
	if ref != nil {
		return nil, ref
	}
	turn := &laneTurn{lane: l, user: w.user, waited: !atOnce}
	if atOnce {
		return turn, nil
	}
	if ref := l.await(ctx, w, turn, min(wait, l.maxWait)); ref != nil {
		return nil, ref
	}
	return turn, nil
}

// await waits for w to be given its turn, for as long as it may and its caller is there.
func (l *lane) await(ctx context.Context, w *laneWaiter, turn *laneTurn, wait time.Duration) *laneRefusal {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-w.decided:
	case <-timer.C:
	case <-ctx.Done():
	}
	// A turn can be given in the moment the wait ends, and it is then the call's to use or give back.
	ref := l.settle(w, wait)
	if ctx.Err() == nil {
		return ref
	}
	if ref == nil {
		turn.leave()
	}
	return &laneRefusal{reason: laneAbandoned}
}

// settle ends w's wait. It is nil when the call has its turn, and otherwise says why it has none, having
// taken it out of the line.
func (l *lane) settle(w *laneWaiter, waited time.Duration) *laneRefusal {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch w.state {
	case hasTurn:
		return nil
	case pushedOut:
		return &laneRefusal{reason: laneFull, limit: l.maxWaiting}
	}
	l.removeLocked(w)
	if w.user.running >= l.userLimit {
		return &laneRefusal{reason: laneUserBusy, limit: l.userLimit, waited: waited}
	}
	return &laneRefusal{reason: laneExpired, limit: l.limit, waited: waited}
}

// join puts the call in the line and gives out what turns are free. atOnce is true when one was its own.
func (l *lane) join(sub string, ask projectCaps) (w *laneWaiter, atOnce bool, ref *laneRefusal) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.applyLocked(ask)
	u := l.users[sub]
	if u == nil {
		u = &laneUser{sub: sub}
		l.users[sub] = u
	}
	if u.running+len(u.waiting) >= l.userHeld {
		return nil, false, &laneRefusal{reason: laneUserFull, limit: l.userHeld}
	}
	w = &laneWaiter{user: u, decided: make(chan struct{})}
	if len(u.waiting) == 0 {
		l.turns = append(l.turns, u)
	}
	u.waiting = append(u.waiting, w)
	l.waiting++
	l.serveLocked()
	if w.state == inLine && l.waiting > l.maxWaiting && !l.makeRoomLocked(u) {
		l.removeLocked(w)
		return nil, false, &laneRefusal{reason: laneFull, limit: l.maxWaiting}
	}
	return w, w.state == hasTurn, nil
}

// makeRoomLocked finds a place in a full line for the first call of a user who has nothing else in it: the
// newest call of the user with the most waiting gives up its own.
func (l *lane) makeRoomLocked(u *laneUser) bool {
	if u.running > 0 || len(u.waiting) > 1 {
		return false
	}
	most := slices.MaxFunc(l.turns, func(a, b *laneUser) int { return len(a.waiting) - len(b.waiting) })
	if len(most.waiting) < 2 {
		return false
	}
	last := most.waiting[len(most.waiting)-1]
	l.removeLocked(last)
	last.decideLocked(pushedOut)
	return true
}

// serveLocked gives every free turn to the next user who may run one more, who then goes to the back.
func (l *lane) serveLocked() {
	for l.running < l.limit {
		i := slices.IndexFunc(l.turns, func(u *laneUser) bool { return u.running < l.userLimit })
		if i < 0 {
			return
		}
		u := l.turns[i]
		w := u.waiting[0]
		l.turns = slices.Delete(l.turns, i, i+1)
		u.waiting = slices.Delete(u.waiting, 0, 1)
		if len(u.waiting) > 0 {
			l.turns = append(l.turns, u)
		}
		l.waiting--
		l.running++
		u.running++
		w.decideLocked(hasTurn)
	}
}

func (l *lane) removeLocked(w *laneWaiter) {
	u := w.user
	u.waiting = slices.DeleteFunc(u.waiting, func(other *laneWaiter) bool { return other == w })
	l.waiting--
	if len(u.waiting) == 0 {
		l.turns = slices.DeleteFunc(l.turns, func(other *laneUser) bool { return other == u })
	}
	l.forgetLocked(u)
}

func (l *lane) forgetLocked(u *laneUser) {
	if u.running == 0 && len(u.waiting) == 0 {
		delete(l.users, u.sub)
	}
}

// leave gives the turn back and hands it to the next in line.
func (t *laneTurn) leave() {
	t.once.Do(func() {
		l := t.lane
		l.mu.Lock()
		defer l.mu.Unlock()
		l.running--
		t.user.running--
		l.serveLocked()
		l.forgetLocked(t.user)
	})
}
