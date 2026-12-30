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
}

// projectCaps is what the project's own mcp_app.limits asks of a lane. Below 1 asks for nothing.
type projectCaps struct{ perUser, perProject int }

// The reasons a lane refuses a call.
const (
	laneUserFull  = "user_full"
	laneFull      = "project_full"
	laneExpired   = "wait_expired"
	laneAbandoned = "abandoned"
)

// laneRefusal is why a call got no turn, and the number that decided it.
type laneRefusal struct {
	reason string
	limit  int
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

// laneWaiter is one call's place. ready is closed when it is given a turn.
type laneWaiter struct {
	user    *laneUser
	ready   chan struct{}
	granted bool
}

func newLane(cfg laneConfig) *lane {
	l := &lane{laneConfig: cfg, users: map[string]*laneUser{}}
	l.applyLocked(projectCaps{})
	return l
}

// applyLocked works out the caps in force. Where there is more than one turn, one user never holds them
// all, so a user whose calls are slow cannot shut the others out.
func (l *lane) applyLocked(ask projectCaps) {
	perUser := lowered(l.perUser, ask.perUser)
	l.limit = lowered(l.size, ask.perProject)
	l.userLimit = lowered(min(perUser, max(1, l.limit-1)), l.userMax)
	l.userHeld = perUser + l.waitingPerUser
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

// enter takes a turn for sub, waiting for one if it must. A caller that goes away while it waits leaves
// the line at once.
func (l *lane) enter(ctx context.Context, sub string, ask projectCaps) (*laneTurn, *laneRefusal) {
	w, ref := l.join(sub, ask)
	if ref != nil {
		return nil, ref
	}
	turn := &laneTurn{lane: l, user: w.user}
	select {
	case <-w.ready:
		return turn, nil
	default:
	}
	turn.waited = true
	if ref := l.await(ctx, w, turn); ref != nil {
		return nil, ref
	}
	return turn, nil
}

// await waits for w to be given its turn, for as long as a call may wait and its caller is there.
func (l *lane) await(ctx context.Context, w *laneWaiter, turn *laneTurn) *laneRefusal {
	timer := time.NewTimer(l.maxWait)
	defer timer.Stop()
	select {
	case <-w.ready:
	case <-timer.C:
	case <-ctx.Done():
	}
	// A turn can be given in the moment the wait ends, and it is then the call's to use or give back.
	granted := !l.abandon(w)
	if ctx.Err() != nil {
		if granted {
			turn.leave()
		}
		return &laneRefusal{reason: laneAbandoned}
	}
	if !granted {
		return &laneRefusal{reason: laneExpired, limit: l.limitNow()}
	}
	return nil
}

func (l *lane) limitNow() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

// join puts the call in the line and gives out what turns are free, which may be its own.
func (l *lane) join(sub string, ask projectCaps) (*laneWaiter, *laneRefusal) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.applyLocked(ask)
	u := l.users[sub]
	if u == nil {
		u = &laneUser{sub: sub}
		l.users[sub] = u
	}
	if u.running+len(u.waiting) >= l.userHeld {
		return nil, &laneRefusal{reason: laneUserFull, limit: l.userHeld}
	}
	w := &laneWaiter{user: u, ready: make(chan struct{})}
	if len(u.waiting) == 0 {
		l.turns = append(l.turns, u)
	}
	u.waiting = append(u.waiting, w)
	l.waiting++
	l.serveLocked()
	if !w.granted && l.waiting > l.maxWaiting {
		l.removeLocked(w)
		return nil, &laneRefusal{reason: laneFull, limit: l.maxWaiting}
	}
	return w, nil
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
		w.granted = true
		close(w.ready)
	}
}

// abandon takes a call that is still waiting out of the line. It is false when the call has its turn.
func (l *lane) abandon(w *laneWaiter) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w.granted {
		return false
	}
	l.removeLocked(w)
	return true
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
