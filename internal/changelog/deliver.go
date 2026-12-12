package changelog

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/modelhooks"
)

// caller is the part of modelhooks.Dispatcher the sender uses.
type caller interface {
	Call(ctx context.Context, url, event string, cfg modelhooks.HookConfigView, payload []byte, depth int) modelhooks.Outcome
}

// sender delivers hook calls on its own capped pool, apart from request handling.
type sender struct {
	call    caller
	resolve func(function string) (string, error)
	// workers caps calls in flight, so a burst of changes cannot take every function slot.
	workers int
	// attempts is how many times a hook that does not answer is called before giving up.
	attempts int
	backoff  func(attempt int) time.Duration
	// dead receives a delivery whose attempts ran out. Nil keeps the old behaviour of logging it.
	dead deadSink
}

// AfterHookTimeout is how long the listener waits for a hook that declares no timeout of its own.
// A hook that calls out to another service needs longer than the two seconds a before hook gets,
// and the change log, unlike a request, has no caller waiting. Set a hook's `timeout` to change it.
const AfterHookTimeout = 10 * time.Second

// deadLetterWrite bounds saving one dead letter, so a stuck database cannot stall a worker.
const deadLetterWrite = 5 * time.Second

// defaultBackoff doubles from half a second, capped at ten.
func defaultBackoff(attempt int) time.Duration {
	d := 500 * time.Millisecond << min(attempt, 5)
	return min(d, 10*time.Second)
}

// sendAll delivers every call and returns once each has answered or been given up on.
//
// An error means the context ended first, so some call may not have been made, and the caller must
// not move the slot past these changes.
func (s *sender) sendAll(ctx context.Context, ds []Delivery) error {
	slots := make(chan struct{}, max(s.workers, 1))
	var wg sync.WaitGroup
	for _, d := range ds {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}
		wg.Add(1)
		go func(d Delivery) {
			defer wg.Done()
			defer func() { <-slots }()
			s.sendOne(ctx, d)
		}(d)
	}
	wg.Wait()
	return ctx.Err()
}

// sendOne calls one hook, retrying while it does not answer.
func (s *sender) sendOne(ctx context.Context, d Delivery) {
	log := Log().WithFields(logrus.Fields{
		"event":       d.Event,
		"function":    d.Function,
		"delivery_id": d.DeliveryID,
	})
	var reason string
	for attempt := 0; attempt < s.attempts; attempt++ {
		if attempt > 0 && !sleep(ctx, s.backoff(attempt-1)) {
			return
		}
		var done bool
		if reason, done = s.try(ctx, d, log); done {
			return
		}
		log.WithFields(logrus.Fields{"attempt": attempt + 1, "reason": reason}).Warn("after hook did not answer")
	}
	if ctx.Err() == nil {
		s.giveUp(ctx, d, reason, log)
	}
}

// giveUp keeps a delivery whose attempts ran out as a dead letter, so the slot can move on without
// losing it. A store that fails leaves the delivery lost, as it was before dead letters, and says so.
func (s *sender) giveUp(ctx context.Context, d Delivery, reason string, log *logrus.Entry) {
	log = log.WithField("attempts", s.attempts)
	if s.dead == nil {
		log.Error("after hook gave up; this change was not delivered")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deadLetterWrite)
	defer cancel()
	if err := s.dead.Save(ctx, newDeadLetter(d, s.attempts, reason)); err != nil {
		log.WithError(err).Error("after hook gave up and the dead letter could not be saved; this change was not delivered")
		return
	}
	log.Error("after hook gave up; the delivery is kept as a dead letter and can be replayed")
}

// try makes one call. done is true when the hook answered, whatever it said.
func (s *sender) try(ctx context.Context, d Delivery, log *logrus.Entry) (string, bool) {
	url, err := s.resolve(d.Function)
	if err != nil {
		return fmt.Sprintf("resolving the function: %v", err), false
	}
	view := withDefaultTimeout(d.View)
	// The limit is enforced here as well as by the dispatcher, so a caller that ignores it still
	// cannot hold a worker past it.
	callCtx, cancel := context.WithTimeout(ctx, view.Timeout())
	defer cancel()
	outcome := s.call.Call(callCtx, url, d.Event, view, d.Body, d.Depth)
	if ctx.Err() == nil && callCtx.Err() != nil {
		outcome = modelhooks.Outcome{Kind: modelhooks.OutcomeUnavailable, Reason: callCtx.Err().Error()}
	}
	switch outcome.Kind {
	case modelhooks.OutcomeUnavailable:
		return describeFailure(outcome.Reason, view), false
	case modelhooks.OutcomeReject:
		// The write is committed and cannot be undone, so a 4xx is only worth a line.
		log.WithField("status", outcome.Status).Warn("after hook rejected, but the write already happened")
	}
	return "", true
}

// sleep waits d, or reports false if the context ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// withDefaultTimeout gives a hook with no timeout of its own the after-hook default.
func withDefaultTimeout(v modelhooks.HookConfigView) modelhooks.HookConfigView {
	if v.TimeoutMs <= 0 {
		v.TimeoutMs = int(AfterHookTimeout / time.Millisecond)
	}
	return v
}

// describeFailure names a call that ran past its limit as a timeout, which the dispatcher reports
// only as a context error.
func describeFailure(reason string, v modelhooks.HookConfigView) string {
	if strings.Contains(reason, "deadline exceeded") {
		return fmt.Sprintf("timed out after %dms: %s", v.TimeoutMs, reason)
	}
	return reason
}
