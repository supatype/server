package gateway

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testLane is a lane with room for size calls and a wait long enough that no test meets it by accident.
func testLane(size int, mutate ...func(*laneConfig)) *lane {
	cfg := laneConfig{name: "data", size: size, perUser: 10, waitingPerUser: 20, maxWaiting: 100, maxWait: 10 * time.Second}
	for _, m := range mutate {
		m(&cfg)
	}
	return newLane(cfg)
}

func (l *lane) counts() (running, waiting, users, turns int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.running, l.waiting, len(l.users), len(l.turns)
}

func (l *lane) waitingNow() int { _, waiting, _, _ := l.counts(); return waiting }

// assertEmpty checks that nothing is left in the lane. A client has its answer a moment before the turn is
// given back, so it allows for that.
func assertEmpty(t *testing.T, l *lane) {
	t.Helper()
	left := func() int {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.running + l.calls + l.waiting + len(l.users) + len(l.turns)
	}
	for end := time.Now().Add(time.Second); left() != 0 && time.Now().Before(end); time.Sleep(time.Millisecond) {
	}
	if left() != 0 {
		running, waiting, users, turns := l.counts()
		t.Errorf("left behind: %d running, %d waiting, %d users, %d turns", running, waiting, users, turns)
	}
}

func mustEnter(t *testing.T, l *lane, sub string) *laneTurn {
	t.Helper()
	turn, ref := l.enter(t.Context(), visitor{sub: sub}, projectCaps{}, time.Minute)
	if ref != nil {
		t.Fatalf("%s refused: %+v", sub, ref)
	}
	return turn
}

// queue puts calls in the line one after another, so their order is known, and reports each as it is
// served on the returned channel.
func queue(t *testing.T, l *lane, subs ...string) (served chan string, turns chan *laneTurn) {
	t.Helper()
	served, turns = make(chan string, len(subs)), make(chan *laneTurn, len(subs))
	for _, sub := range subs {
		before := l.waitingNow()
		go func() {
			turn, ref := l.enter(context.Background(), visitor{sub: sub}, projectCaps{}, time.Minute)
			if ref != nil {
				served <- fmt.Sprintf("%s refused: %+v", sub, ref)
				return
			}
			served <- sub
			turns <- turn
		}()
		eventually(t, sub+" is waiting", func() bool { return l.waitingNow() == before+1 })
	}
	return served, turns
}

// drainInOrder gives back the turn held, then each turn as it is given, and returns the order served.
func drainInOrder(held *laneTurn, served chan string, turns chan *laneTurn, n int) []string {
	var order []string
	for range n {
		held.leave()
		order = append(order, <-served)
		held = <-turns
	}
	held.leave()
	return order
}

// upTo is a random number under n.
func upTo(n int) time.Duration {
	return time.Duration(rand.IntN(n)) // #nosec G404 -- a test's timing, not security-sensitive
}

func TestTurnsGoRoundTheUsersAndEachUsersCallsStayInOrder(t *testing.T) {
	l := testLane(1)
	held := mustEnter(t, l, "x")
	served, turns := queue(t, l, "a", "a", "a", "a", "b", "c", "c")
	got := drainInOrder(held, served, turns, 7)
	if want := []string{"a", "b", "c", "a", "c", "a", "a"}; !slices.Equal(got, want) {
		t.Errorf("served %v, want %v", got, want)
	}
	assertEmpty(t, l)
}

func TestWithinAUserTheFirstCallIsServedFirst(t *testing.T) {
	l := testLane(1)
	held := mustEnter(t, l, "x")
	var waiters []*laneWaiter
	for range 4 {
		w, _, ref := l.join(visitor{sub: "a"}, projectCaps{})
		if ref != nil {
			t.Fatal(ref)
		}
		waiters = append(waiters, w)
	}
	for i, w := range waiters {
		held.leave()
		<-w.decided
		if i+1 < len(waiters) && waiters[i+1].state != inLine {
			t.Fatalf("call %d was served before its turn", i+1)
		}
		held = &laneTurn{lane: l, user: w.user}
	}
	held.leave()
	assertEmpty(t, l)
}

// A user whose calls never end must not be able to shut the others out.
func TestOneUserNeverHoldsEveryTurn(t *testing.T) {
	l := testLane(8)
	for range 7 {
		mustEnter(t, l, "a")
	}
	queue(t, l, "a", "a")
	if turn := mustEnter(t, l, "b"); turn.waited {
		t.Error("b waited behind a although a turn was free")
	}
	if one := testLane(1); mustEnter(t, one, "a").waited {
		t.Error("the only turn of a lane of one is anybody's")
	}
}

func TestAUserHasThirtyCallsAtMostWhateverTheLanesSize(t *testing.T) {
	for _, size := range []int{1, 3, 8, 16} {
		l := testLane(size)
		for i := range 30 {
			if _, _, ref := l.join(visitor{sub: "a"}, projectCaps{}); ref != nil {
				t.Fatalf("size %d: call %d refused: %+v", size, i+1, ref)
			}
		}
		if _, _, ref := l.join(visitor{sub: "a"}, projectCaps{}); ref == nil || *ref != (laneRefusal{reason: laneUserFull, limit: 30}) {
			t.Errorf("size %d: the 31st call = %+v, want user_full at 30", size, ref)
		}
		if _, _, ref := l.join(visitor{sub: "b"}, projectCaps{}); ref != nil {
			t.Errorf("size %d: another user was refused: %+v", size, ref)
		}
	}
}

func TestAProjectHoldsSoManyWaitingAndNoMore(t *testing.T) {
	l := testLane(1, func(c *laneConfig) { c.maxWaiting = 3 })
	mustEnter(t, l, "x")
	queue(t, l, "a", "b", "c")
	if _, _, ref := l.join(visitor{sub: "d"}, projectCaps{}); ref == nil || *ref != (laneRefusal{reason: laneFull, limit: 3}) {
		t.Errorf("the 4th waiting call = %+v, want project_full at 3", ref)
	}
	if _, waiting, users, turns := l.counts(); waiting != 3 || users != 4 || turns != 3 {
		t.Errorf("the refused call stayed: %d waiting, %d users, %d turns", waiting, users, turns)
	}
}

func TestACallThatWaitsTooLongIsRefusedAndLeavesTheLine(t *testing.T) {
	l := testLane(2, func(c *laneConfig) { c.maxWait = 20 * time.Millisecond })
	one, two := mustEnter(t, l, "a"), mustEnter(t, l, "b")
	if _, ref := l.enter(t.Context(), visitor{sub: "c"}, projectCaps{}, time.Minute); ref == nil || *ref != (laneRefusal{reason: laneExpired, limit: 2, waited: 20 * time.Millisecond}) {
		t.Errorf("refusal = %+v, want wait_expired at 2", ref)
	}
	one.leave()
	two.leave()
	assertEmpty(t, l)
}

func TestACallerThatGoesAwayLeavesTheLineAtOnce(t *testing.T) {
	l := testLane(1)
	held := mustEnter(t, l, "x")
	ctx, cancel := context.WithCancel(t.Context())
	gone := make(chan *laneRefusal)
	go func() { _, ref := l.enter(ctx, visitor{sub: "a"}, projectCaps{}, time.Minute); gone <- ref }()
	eventually(t, "a is waiting", func() bool { return l.waitingNow() == 1 })
	cancel()
	if ref := <-gone; ref == nil || ref.reason != laneAbandoned {
		t.Errorf("refusal = %+v, want abandoned", ref)
	}
	held.leave()
	assertEmpty(t, l)
}

// The turn can come in the moment the caller goes: it must go back, or the lane is one short for good.
func TestATurnGivenToACallerThatHasGoneIsGivenBack(t *testing.T) {
	l := testLane(1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w, atOnce, _ := l.join(visitor{sub: "a"}, projectCaps{})
	if !atOnce {
		t.Fatal("the lane was free")
	}
	if ref := l.await(ctx, w, &laneTurn{lane: l, user: w.user}, time.Minute); ref == nil || ref.reason != laneAbandoned {
		t.Errorf("refusal = %+v, want abandoned", ref)
	}
	assertEmpty(t, l)
}

func TestATurnIsGivenBackOnce(t *testing.T) {
	l := testLane(2)
	first, second := mustEnter(t, l, "a"), mustEnter(t, l, "b")
	first.leave()
	first.leave()
	if running, _, _, _ := l.counts(); running != 1 {
		t.Errorf("%d running after one turn was given back twice, want 1", running)
	}
	second.leave()
	assertEmpty(t, l)
}

func TestAProjectsOwnCapsLowerALaneAndNeverRaiseIt(t *testing.T) {
	for name, c := range map[string]struct {
		ask               projectCaps
		limit, user, held int
	}{
		"nothing asked":       {projectCaps{}, 8, 7, 30},
		"four a user":         {projectCaps{perUser: 4}, 8, 4, 24},
		"above the ceiling":   {projectCaps{perUser: 50, perProject: 500}, 8, 7, 30},
		"a value that is bad": {projectCaps{perUser: -1, perProject: 0}, 8, 7, 30},
		"two a project":       {projectCaps{perProject: 2}, 2, 1, 30},
		"one a project":       {projectCaps{perProject: 1}, 1, 1, 30},
	} {
		l := testLane(8)
		l.applyLocked(c.ask)
		if l.limit != c.limit || l.userLimit != c.user || l.userHeld != c.held {
			t.Errorf("%s: %d at once, %d a user, %d held; want %d, %d, %d", name, l.limit, l.userLimit, l.userHeld, c.limit, c.user, c.held)
		}
	}
}

// Many callers that finish, give up and go away at random: the lane never runs more than it may, for a user
// or in all, and has nothing left in it at the end.
func TestALaneKeepsItsCountUnderEveryKindOfExit(t *testing.T) {
	l := testLane(5, func(c *laneConfig) { c.perUser, c.maxWait = 3, 3*time.Millisecond })
	var wg sync.WaitGroup
	for i := range 600 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), upTo(5000)*time.Microsecond)
			defer cancel()
			turn, _ := l.enter(ctx, visitor{sub: fmt.Sprintf("u%d", i%7)}, projectCaps{}, time.Minute)
			if turn == nil {
				return
			}
			defer turn.leave()
			l.mu.Lock()
			running, user := l.running, turn.user.running
			l.mu.Unlock()
			if running > 5 || user > 3 {
				t.Errorf("%d running, %d for one user; want at most 5 and 3", running, user)
			}
			time.Sleep(upTo(300) * time.Microsecond)
		}()
	}
	wg.Wait()
	assertEmpty(t, l)
}

// Users with nothing in a full line push out the newest calls of those with the most. A call that is pushed
// out has no turn: it must not run, and must not give back a turn it never had.
func TestACallPushedOutOfAFullLineNeverRuns(t *testing.T) {
	const size, callers, calls = 8, 48, 400
	l := testLane(size, func(c *laneConfig) { c.maxWaiting, c.maxWait = 12, 50*time.Millisecond })
	var running, pushedOut atomic.Int64
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() {
			for n := range calls {
				sub := fmt.Sprintf("heavy%d", i%3)
				if i%2 == 0 {
					sub = fmt.Sprintf("new%d-%d", i, n)
				}
				turn, ref := l.enter(context.Background(), visitor{sub: sub}, projectCaps{}, time.Minute)
				if ref != nil {
					if ref.reason == laneFull {
						pushedOut.Add(1)
					}
					continue
				}
				if now := running.Add(1); now > size {
					t.Errorf("%d calls run at once, want at most %d", now, size)
				}
				if counted, _, _, _ := l.counts(); counted < 1 || counted > size {
					t.Errorf("the lane counts %d running, want 1 to %d", counted, size)
				}
				time.Sleep(upTo(50) * time.Microsecond)
				running.Add(-1)
				turn.leave()
			}
		})
	}
	wg.Wait()
	if pushedOut.Load() == 0 {
		t.Error("no call was refused for a full line, so this proves nothing")
	}
	assertEmpty(t, l)
}

// What noPlace says beforehand is what joining the line then says, in every state of the lane.
func TestNoPlaceAgreesWithTheLine(t *testing.T) {
	said := map[string]int{}
	for round := range 300 {
		l := testLane(1+round%4, func(c *laneConfig) { c.perUser, c.waitingPerUser, c.maxWaiting = 2, 2, 3 })
		caps := projectCaps{perUser: round % 3, perProject: round % 5}
		for range 25 {
			v := visitor{sub: fmt.Sprintf("u%d", upTo(5)), ofFunction: upTo(3) == 0}
			before := l.noPlace(v.sub, caps)
			_, _, ref := l.join(v, caps)
			if v.ofFunction {
				continue
			}
			if (before == nil) != (ref == nil) || ref != nil && *before != *ref {
				t.Fatalf("round %d: noPlace says %+v and the line %+v", round, before, ref)
			}
			if ref != nil {
				said[ref.reason]++
			}
		}
	}
	if said[laneFull] == 0 || said[laneUserFull] == 0 {
		t.Errorf("refusals seen: %v, want both kinds", said)
	}
}
