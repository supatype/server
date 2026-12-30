package bodybudget

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEachLimitRefusesWithItsOwnNumber(t *testing.T) {
	b := budget()
	shares := []*Share{mustTake(t, b, ask("p", "a", mib)), mustTake(t, b, ask("p", "a", mib))}
	refusedFor(t, b, ask("p", "a", smallBody), Refusal{Reason: OwnShare, Limit: 2 * mib})
	shares = append(shares, mustTake(t, b, ask("p", "b", mib/4)))
	refusedFor(t, b, ask("p", "c", mib), Refusal{Limit: 3 * mib})
	refusedFor(t, b, ask("q", "a", mib), Refusal{Limit: 4 * mib})
	for _, s := range shares {
		s.Release()
		s.Release()
	}
	assertEmpty(t, b)
}

func TestLargeBodiesLeaveRoomForSmallOnes(t *testing.T) {
	for name, of := range map[string]Shares{
		"of the whole":     {Size: 4 * mib, PerUser: 2 * mib, PerProject: 8 * mib},
		"of the project's": {Size: 8 * mib, PerUser: 2 * mib, PerProject: 4 * mib},
	} {
		t.Run(name, func(t *testing.T) {
			b := budget(func(l *Limits) { l.Shares = of })
			for _, user := range []string{"a", "b", "c"} {
				mustTake(t, b, ask("p", user, mib))
			}
			refusedFor(t, b, ask("p", "d", smallBody+1), Refusal{Limit: 4 * mib})
			for range mib / smallBody {
				mustTake(t, b, ask("p", "e", smallBody))
			}
			refusedFor(t, b, ask("p", "f", smallBody), Refusal{Limit: 4 * mib})
			mustTake(t, b, ask("p", "f", tinyBody)) // which takes nothing
		})
	}
}

func TestABudgetAlwaysHasRoomForOneLargestBody(t *testing.T) {
	b := New(Limits{Shares: Shares{Size: 10, PerUser: 1, PerProject: 1}, Largest: mib})
	mustTake(t, b, ask("p", "a", mib)).Release()
	if l := b.Limits(); l.PerUser != mib || l.PerProject <= mib || l.Size <= mib {
		t.Errorf("limits = %+v", l)
	}
}

// waitInLine asks for room for each user in order, and reports each on the channel as it gets it.
func waitInLine(t *testing.T, b *Budget, n int64, users ...string) (got chan string, shares chan *Share) {
	t.Helper()
	got, shares = make(chan string, len(users)), make(chan *Share, len(users))
	for _, user := range users {
		before := waitingNow(b.bytes)
		go func() {
			s, ref := b.Take(context.Background(), patient("p", user, n))
			if ref != nil {
				got <- fmt.Sprintf("%s refused %+v", user, *ref)
				return
			}
			shares <- s
			got <- user
		}()
		eventually(t, user+" waits", func() bool { return waitingNow(b.bytes) == before+1 })
	}
	return got, shares
}

func TestRoomGoesRoundTheUsersThatWait(t *testing.T) {
	b := budget(func(l *Limits) { l.PerProject = 4 * mib })
	first := []*Share{mustTake(t, b, ask("p", "x", mib)), mustTake(t, b, ask("p", "y", mib)), mustTake(t, b, ask("p", "z", mib))}
	got, shares := waitInLine(t, b, mib, "a", "a", "a", "b", "c", "c")
	var order []string
	held := first[0]
	for range 6 {
		held.Release()
		order = append(order, <-got)
		held = <-shares
	}
	if want := []string{"a", "b", "c", "a", "c", "a"}; !slices.Equal(order, want) {
		t.Errorf("served %v, want %v", order, want)
	}
	held.Release()
	first[1].Release()
	first[2].Release()
	assertEmpty(t, b)
}

// Who is held up only by their own bodies holds nobody else up; who is held up by the project's keeps their
// turn before others of the project, and not before another project.
func TestWhoMayPassWhoInTheLine(t *testing.T) {
	b := budget(func(l *Limits) { l.Size = 8 * mib })
	own := []*Share{mustTake(t, b, ask("p", "a", mib)), mustTake(t, b, ask("p", "a", mib))}
	got, shares := waitInLine(t, b, mib/8, "a")
	mustTake(t, b, patient("p", "b", mib/8)).Release()
	own = append(own, mustTake(t, b, ask("p", "c", mib/8)))
	big, _ := waitInLine(t, b, mib, "d")
	refusedFor(t, b, ask("p", "e", mib/8), Refusal{Limit: 8 * mib})
	mustTake(t, b, ask("q", "e", mib)).Release()
	mustTake(t, b, ask("p", "e", smallBody)).Release()
	for _, s := range own {
		s.Release()
	}
	if a, d := <-got, <-big; a != "a" || d != "d" {
		t.Errorf("served %q and %q", a, d)
	}
	(<-shares).Release()
}

// The wait of one that gives up may be all that held the next one up.
func TestWhoLeavesTheLineLetsTheNextOneOn(t *testing.T) {
	b := budget()
	held := []*Share{mustTake(t, b, ask("p", "x", mib)), mustTake(t, b, ask("p", "y", mib))}
	ctx, cancel := context.WithCancel(t.Context())
	left := make(chan *Refusal, 1)
	go func() { _, ref := b.Take(ctx, patient("p", "a", mib)); left <- ref }()
	eventually(t, "a waits", func() bool { return waitingNow(b.bytes) == 1 })
	got, shares := waitInLine(t, b, mib/8, "b")
	cancel()
	if ref := <-left; ref == nil || ref.Reason != Abandoned {
		t.Errorf("who left: %+v", ref)
	}
	if who := <-got; who != "b" {
		t.Errorf("then %q", who)
	}
	for _, s := range append(held, <-shares) {
		s.Release()
	}
	assertEmpty(t, b)
}

func TestAWaitForRoomEnds(t *testing.T) {
	b := budget()
	defer mustTake(t, b, ask("p", "a", mib)).Release()
	defer mustTake(t, b, ask("p", "a", mib)).Release()
	a := ask("p", "a", mib)
	a.Until = time.Now().Add(30 * time.Millisecond)
	start := time.Now()
	refusedFor(t, b, a, Refusal{Reason: OwnShare, Limit: 2 * mib})
	if took := time.Since(start); took < 25*time.Millisecond {
		t.Errorf("refused after %v", took)
	}
}

func TestAFullLineMakesRoomForAUserWithNothing(t *testing.T) {
	b := budget(func(l *Limits) { l.MaxWaiting = 3 })
	mustTake(t, b, ask("p", "x", mib))
	mustTake(t, b, ask("p", "x", mib))
	got, _ := waitInLine(t, b, mib, "a", "b", "b")
	refusedFor(t, b, patient("p", "x", mib), Refusal{Reason: LineFull, Limit: 3})
	refusedFor(t, b, patient("p", "a", mib), Refusal{Reason: LineFull, Limit: 3})
	go func() { _, _ = b.Take(context.Background(), patient("p", "c", mib)) }()
	if out := <-got; out != fmt.Sprintf("b refused %+v", Refusal{Reason: LineFull, Limit: 3}) {
		t.Errorf("who made room: %s", out)
	}
	refusedFor(t, b, patient("p", "d", mib), Refusal{Reason: LineFull, Limit: 3})
	if n := waitingNow(b.bytes); n != 3 {
		t.Errorf("%d waiting, want 3", n)
	}
}

// Room given in the moment its caller leaves goes back.
func TestRoomGivenToACallerThatHasGoneIsGivenBack(t *testing.T) {
	b := budget()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 200 {
		held := mustTake(t, b, patient("p", "a", mib))
		other := mustTake(t, b, patient("p", "a", mib))
		go held.Release()
		if s, ref := b.Take(ctx, patient("p", "a", mib)); ref == nil {
			s.Release()
		} else if ref.Reason != Abandoned {
			t.Fatalf("%+v", ref)
		}
		other.Release()
	}
	eventually(t, "all is given back", func() bool { held, _, _, _ := b.bytes.state(); return held == 0 })
}

func TestAnUnknownLengthCountsAsTheLargestUntilTheBodyIsRead(t *testing.T) {
	b := budget()
	s := mustTake(t, b, ask("p", "a", -1))
	if _, _, all, large := b.bytes.state(); all != mib || large != mib {
		t.Fatalf("%d held before the body is read, want the largest", all)
	}
	if got, err := s.Read(httptest.NewRecorder(), bodyOf("hello", -1)); err != nil || string(got) != "hello" {
		t.Fatalf("read %q, %v", got, err)
	}
	if _, _, all, large := b.bytes.state(); all != 5 || large != 0 {
		t.Errorf("%d held and %d large after a body of 5 bytes", all, large)
	}
	s.Release()
	assertEmpty(t, b)
}

func TestABodyThatIsNotWhatItSaidIsAnError(t *testing.T) {
	b := budget()
	for name, c := range map[string]struct {
		body   string
		length int64
		large  bool
	}{
		"cut short":          {"half", 8, false},
		"stated too large":   {"x", mib + 1, true},
		"unstated too large": {strings.Repeat("x", mib+1), -1, true},
	} {
		s := mustTake(t, b, ask("p", "a", -1))
		if _, err := s.Read(httptest.NewRecorder(), bodyOf(c.body, c.length)); err == nil || errors.Is(err, ErrTooLarge) != c.large {
			t.Errorf("%s: %v", name, err)
		}
		s.Release()
	}
	assertEmpty(t, b)
}

func TestTheTimeABodyHasFollowsItsLength(t *testing.T) {
	l := Limits{Largest: 4 * mib, Grace: time.Second, Rate: 2 * mib}
	for n, want := range map[int64]time.Duration{0: time.Second, mib: 1500 * time.Millisecond, -1: 3 * time.Second} {
		if got := l.arrival(n); got != want {
			t.Errorf("%d bytes have %v, want %v", n, got, want)
		}
	}
}

// A body of many small values takes many times its length once it is taken apart, so it finds room for that
// too, and waits for it.
func TestABodyFindsRoomForWhatItsValuesTake(t *testing.T) {
	b := budget()
	for _, light := range []string{"[1,2,3]", `{"a":"` + strings.Repeat(`,{[\\\"`, 100<<10) + `"}`} {
		s := mustTake(t, b, ask("p", "a", tinyBody))
		if ref := s.Weigh(t.Context(), []byte(light)); ref != nil || s.values.bytes != 0 {
			t.Errorf("%.20s: %d for its values, %+v", light, s.values.bytes, ref)
		}
	}
	dense := []byte("[" + strings.Repeat("{},", 100<<10) + "{}]")
	first := mustTake(t, b, ask("p", "a", int64(len(dense))))
	if ref := first.Weigh(t.Context(), dense); ref != nil || first.values.bytes != 2*mib {
		t.Errorf("a dense body counts for %d, %+v, want a user's part", first.values.bytes, ref)
	}
	second := mustTake(t, b, ask("p", "b", int64(len(dense))))
	if ref := second.Weigh(t.Context(), dense); ref == nil || *ref != (Refusal{Limit: 2 * mib}) {
		t.Errorf("a second one beside it that does not wait: %+v", ref)
	}
	second.Release()
	second = mustTake(t, b, patient("p", "b", int64(len(dense))))
	done := make(chan *Refusal, 1)
	go func() { done <- second.Weigh(context.Background(), dense) }()
	eventually(t, "it waits", func() bool { return waitingNow(b.values) == 1 })
	first.Release()
	if ref := <-done; ref != nil {
		t.Errorf("a second one that waits: %+v", ref)
	}
	second.Release()
	assertEmpty(t, b)
}

// upTo is a random number under n.
func upTo(n int) time.Duration {
	return time.Duration(rand.IntN(n)) // #nosec G404 -- a test's timing, not security-sensitive
}

// Users who arrive, wait, give up, leave and push each other out at random: what is held never passes a
// limit or goes below nothing, and nothing is left at the end.
func TestABudgetKeepsItsCountUnderEveryKindOfExit(t *testing.T) {
	b := budget(func(l *Limits) { l.MaxWaiting, l.PerProject = 6, 4*mib })
	dense := []byte("[" + strings.Repeat("{},", 30<<10) + "{}]")
	var held, pushedOut atomic.Int64
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			for n := range 200 {
				user := fmt.Sprintf("heavy%d", i%3)
				if i%2 == 0 {
					user = fmt.Sprintf("new%d-%d", i, n)
				}
				ctx, cancel := context.WithTimeout(context.Background(), upTo(4000)*time.Microsecond)
				a := ask("p", user, 300<<10+int64(upTo(700<<10)))
				a.Until = time.Now().Add(upTo(3000) * time.Microsecond)
				s, ref := b.Take(ctx, a)
				if ref == nil {
					if now := held.Add(a.Length); now > 3*mib {
						t.Errorf("%d held by large bodies, want at most 3 MiB", now)
					}
					_ = s.Weigh(ctx, dense)
					time.Sleep(upTo(100) * time.Microsecond)
					held.Add(-a.Length)
					s.Release()
				} else if ref.Reason == LineFull {
					pushedOut.Add(1)
				}
				cancel()
			}
		})
	}
	wg.Wait()
	if pushedOut.Load() == 0 {
		t.Error("the line was never full, so this proves less than it says")
	}
	assertEmpty(t, b)
}

func TestOneProjectCannotTakeEveryPlaceInTheLine(t *testing.T) {
	b := budget(func(l *Limits) { l.PerProject, l.MaxWaiting, l.MaxWaitingOfProject = 4*mib, 4, 2 })
	for _, user := range []string{"x", "y", "z"} {
		mustTake(t, b, ask("p", user, mib))
	}
	waitInLine(t, b, mib, "a", "b")
	refusedFor(t, b, patient("p", "c", mib), Refusal{Reason: LineFull, Limit: 2})
	go func() { _, _ = b.Take(context.Background(), patient("q", "a", mib)) }()
	eventually(t, "another project's waits", func() bool { return waitingNow(b.bytes) == 3 })
}

func TestProjectsTogetherCannotPassTheWholeLine(t *testing.T) {
	b := budget(func(l *Limits) { l.PerProject, l.MaxWaiting, l.MaxWaitingOfProject = 4*mib, 3, 2 })
	for _, user := range []string{"x", "y", "z"} {
		mustTake(t, b, ask("p", user, mib))
	}
	waitInLine(t, b, mib, "a", "b")
	go func() { _, _ = b.Take(context.Background(), patient("q", "a", mib)) }()
	eventually(t, "the line is full", func() bool { return waitingNow(b.bytes) == 3 })
	refusedFor(t, b, patient("r", "a", mib), Refusal{Reason: LineFull, Limit: 3})
}
