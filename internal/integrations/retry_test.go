package integrations

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// fakeClock is a clock the test moves by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// retryService is a service that is off for a recoverable reason, with an attempt the test controls.
func retryService(t *testing.T, clock *fakeClock, attempt func(context.Context) bool) (*Service, *logtest.Hook) {
	t.Helper()
	s := newTestService(t, Deps{Now: clock.now})
	logger, hook := logtest.NewNullLogger()
	s.log = logrus.NewEntry(logger)
	s.attempt = attempt
	s.disable("schema \"integrations\" does not exist", true)
	s.lastAttempt = clock.now()
	s.lastFailLog = time.Time{}
	hook.Reset()
	return s, hook
}

func post(t *testing.T, s *Service) int {
	t.Helper()
	code, _, _ := call(t, s, http.MethodPost, "/events/v1/acme", false)
	return code
}

func TestARecoverableOutageIsRetriedAfterAMinuteAndNotBefore(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_000_000, 0)}
	var tries int32
	s, _ := retryService(t, clock, func(context.Context) bool {
		atomic.AddInt32(&tries, 1)
		return false
	})

	clock.advance(59 * time.Second)
	post(t, s)
	if n := atomic.LoadInt32(&tries); n != 0 {
		t.Fatalf("retried after 59s: %d attempts", n)
	}
	clock.advance(time.Second)
	post(t, s)
	if n := atomic.LoadInt32(&tries); n != 1 {
		t.Fatalf("no retry at one minute: %d attempts", n)
	}
	clock.advance(30 * time.Second)
	post(t, s)
	if n := atomic.LoadInt32(&tries); n != 1 {
		t.Fatalf("retried 30s after the last attempt: %d attempts", n)
	}
	clock.advance(30 * time.Second)
	post(t, s)
	if n := atomic.LoadInt32(&tries); n != 2 {
		t.Fatalf("no second retry a minute after the first: %d attempts", n)
	}
}

func TestASuccessfulRetryTurnsTheRoutesOnAndServesThatRequest(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_000_000, 0)}
	var s *Service
	s, _ = retryService(t, clock, func(context.Context) bool {
		s.setState(Ready, "")
		return true
	})
	clock.advance(time.Minute)
	// A ready feature reaches the events route, which does not know "acme": 404, not the 503 of an off feature.
	if code := post(t, s); code != http.StatusNotFound {
		t.Errorf("the request that triggered the retry answered %d, want 404 from the ready events route", code)
	}
	if state, _ := s.State(); state != Ready {
		t.Errorf("state = %d, want Ready", state)
	}
	if code := post(t, s); code != http.StatusNotFound {
		t.Errorf("a later request answered %d, want 404", code)
	}
}

func TestConcurrentRequestsMakeOneAttemptAndTheOthersGetThe503AtOnce(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_000_000, 0)}
	var tries int32
	started := make(chan struct{})
	release := make(chan struct{})
	s, _ := retryService(t, clock, func(context.Context) bool {
		atomic.AddInt32(&tries, 1)
		close(started)
		<-release
		return false
	})
	clock.advance(time.Minute)

	first := make(chan int, 1)
	go func() { first <- post(t, s) }()
	<-started

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code := post(t, s); code != http.StatusServiceUnavailable {
				t.Errorf("a request during the attempt answered %d, want 503", code)
			}
		}()
	}
	wg.Wait()
	close(release)
	if code := <-first; code != http.StatusServiceUnavailable {
		t.Errorf("the failed attempt's request answered %d, want 503", code)
	}
	if n := atomic.LoadInt32(&tries); n != 1 {
		t.Errorf("%d attempts, want 1", n)
	}
}

func TestAReasonThatNeedsAConfigChangeIsNeverRetried(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_000_000, 0)}
	var tries int32
	s, _ := retryService(t, clock, func(context.Context) bool {
		atomic.AddInt32(&tries, 1)
		return true
	})
	s.disable("per-tenant manifests: one process cannot follow many project databases", false)
	clock.advance(24 * time.Hour)
	if code := post(t, s); code != http.StatusServiceUnavailable {
		t.Errorf("answered %d, want 503", code)
	}
	if n := atomic.LoadInt32(&tries); n != 0 {
		t.Errorf("a non-recoverable reason was retried %d times", n)
	}
}

func TestAFailedRetryIsLoggedAtMostOncePerTenMinutes(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_000_000, 0)}
	var s *Service
	s, hook := retryService(t, clock, func(context.Context) bool {
		s.disable("cannot open the database: refused", true)
		return false
	})
	failures := func() int {
		n := 0
		for _, e := range hook.AllEntries() {
			if e.Level == logrus.ErrorLevel {
				n++
			}
		}
		return n
	}
	for i := 0; i < 5; i++ {
		clock.advance(time.Minute)
		post(t, s)
	}
	if n := failures(); n != 1 {
		t.Errorf("five failed retries in five minutes logged %d errors, want 1", n)
	}
	clock.advance(10 * time.Minute)
	post(t, s)
	if n := failures(); n != 2 {
		t.Errorf("a failure ten minutes after the last log made %d errors in total, want 2", n)
	}
}
