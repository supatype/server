package txwrite

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// holdingPool holds its first Acquire until release is closed, then fails it, so a test can keep a
// caller inside "waiting for a connection" without a database. Later Acquires give up with their context.
type holdingPool struct {
	acquired atomic.Int32
	release  chan struct{}
}

func (p *holdingPool) Acquire(ctx context.Context) (*pgxpool.Conn, error) {
	if p.acquired.Add(1) == 1 {
		<-p.release // the first caller is held in the pool until the test lets it go
		return nil, errors.New("no connection in this test")
	}
	select {
	case <-p.release:
		return nil, errors.New("no connection in this test")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func idOf(sub string) Identity {
	return Identity{Claims: map[string]any{"role": AppRole, "sub": sub}}
}

// M5: a second call by the same user does not reach the pool while the first is in it. It waits out the
// acquire timeout and answers 503 busy with Retry-After, and another user is not held by it.
func TestM5OneConnectionPerUserAtAGivenTime(t *testing.T) {
	pool := &holdingPool{release: make(chan struct{})}
	ex := New(Config{Pool: pool, AcquireTimeout: 50 * time.Millisecond})

	first := make(chan error, 1)
	go func() { _, err := ex.Begin(context.Background(), idOf("u1"), BeginOptions{}); first <- err }()
	waitFor(t, func() bool { return pool.acquired.Load() == 1 })

	_, err := ex.Begin(context.Background(), idOf("u1"), BeginOptions{})
	assertAnswer(t, err, http.StatusServiceUnavailable, CodeBusy)
	var e *Error
	if errors.As(err, &e) && e.RetryAfter != 1 {
		t.Errorf("Retry-After = %d, want 1", e.RetryAfter)
	}
	if got := pool.acquired.Load(); got != 1 {
		t.Errorf("the pool was asked %d times, want 1: the second call must not have reached it", got)
	}

	other := make(chan error, 1)
	go func() { _, err := ex.Begin(context.Background(), idOf("u2"), BeginOptions{}); other <- err }()
	waitFor(t, func() bool { return pool.acquired.Load() == 2 })
	close(pool.release)
	for _, c := range []chan error{first, other} {
		if err := <-c; err == nil {
			t.Error("the fake pool never gives a connection")
		}
	}
}

// A call that fails to get a connection gives its slot back, or the user would be locked out.
func TestM5AFailedAcquireFreesTheSlot(t *testing.T) {
	pool := &holdingPool{release: make(chan struct{})}
	close(pool.release)
	ex := New(Config{Pool: pool, AcquireTimeout: 50 * time.Millisecond})
	for i := 0; i < 3; i++ {
		if _, err := ex.Begin(context.Background(), idOf("u1"), BeginOptions{}); err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("attempt %d: %v, want the pool's own failure, not a busy answer from a leaked slot", i, err)
		}
		var e *Error
		if _, err := ex.Begin(context.Background(), idOf("u1"), BeginOptions{}); errors.As(err, &e) && e.Code == CodeBusy {
			t.Fatalf("attempt %d: busy, so an earlier call kept the slot", i)
		}
	}
}

// A waiter that gives up leaves no entry behind once the holder is done.
func TestM5AGivenUpWaiterLeavesNothing(t *testing.T) {
	var s userSlots
	release, err := s.take(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.take(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	release()
	if len(s.slots) != 0 {
		t.Errorf("%d slots kept after every holder and waiter left", len(s.slots))
	}
}

func TestM5TheCallersOwnCancelIsPassedThrough(t *testing.T) {
	pool := &holdingPool{release: make(chan struct{})}
	defer close(pool.release)
	ex := New(Config{Pool: pool, AcquireTimeout: time.Second})
	holder := make(chan struct{})
	go func() { _, _ = ex.Begin(context.Background(), idOf("u1"), BeginOptions{}); close(holder) }()
	waitFor(t, func() bool { return pool.acquired.Load() == 1 })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ex.Begin(ctx, idOf("u1"), BeginOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the caller's own cancel", err)
	}
}

// A slot is given back once however often it is released, or a second Close would free another call's slot.
func TestM5ReleasingTwiceFreesOnce(t *testing.T) {
	var s userSlots
	release, err := s.take(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	second, err := s.take(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.take(ctx, "k"); err == nil {
		t.Error("a second release freed a slot somebody else holds")
	}
	second()
}

func TestM5SlotKeysSeparateProjectsAndUsers(t *testing.T) {
	a, b := slotKey(idOf("u1"), "p1"), slotKey(idOf("u1"), "p2")
	c, d := slotKey(idOf("u2"), "p1"), slotKey(Identity{}, "p1")
	seen := map[string]bool{a: true, b: true, c: true, d: true}
	if len(seen) != 4 {
		t.Errorf("keys collide: %q %q %q %q", a, b, c, d)
	}
}

func TestM5SlotsAreSafeUnderConcurrency(t *testing.T) {
	var s userSlots
	var wg sync.WaitGroup
	var inside, worst atomic.Int32
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := s.take(context.Background(), "k")
			if err != nil {
				t.Error(err)
				return
			}
			n := inside.Add(1)
			for {
				w := worst.Load()
				if n <= w || worst.CompareAndSwap(w, n) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			inside.Add(-1)
			release()
		}()
	}
	wg.Wait()
	if worst.Load() != 1 {
		t.Errorf("%d callers held one user's slot at once", worst.Load())
	}
	if len(s.slots) != 0 {
		t.Errorf("%d slots left", len(s.slots))
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(time.Millisecond)
	}
}
