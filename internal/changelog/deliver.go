package changelog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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
	dead DeadLetterStore
}

// AfterHookTimeout is how long the listener waits for a hook that declares no timeout of its own.
// A hook that calls out to another service needs longer than the two seconds (modelhooks.DefaultTimeout)
// a request-path hook gets, and the change log, unlike a request, has no caller waiting. Set a hook's
// `timeout` to change it. The listener's dispatcher is built with this as its default
// (modelhooks.Dispatcher.WithDefaultTimeout), and attemptOnce holds a call to it as a second guard.
// It is unrelated to modelhooks' afterHookTimeout, the 30 s bound on a request's whole after-phase.
const AfterHookTimeout = 10 * time.Second

// deadLetterWrite bounds saving one dead letter, so a stuck database cannot stall a worker.
const deadLetterWrite = 5 * time.Second

// defaultBackoff doubles from half a second, capped at ten.
func defaultBackoff(attempt int) time.Duration {
	d := 500 * time.Millisecond << min(attempt, 5)
	return min(d, 10*time.Second)
}

// orderedCalls is one save's calls to one hook, read back one at a time and sent in order.
type orderedCalls interface {
	count() int
	delivery(i int) (Delivery, error)
}

// giveUpAfter is how many calls of one save in a row may use up their attempts before the rest go to
// the dead letters untried. A hook that is down, or too slow for its calls, would otherwise hold every
// other hook back for minutes a call, and a save can be hundreds of calls. One that cannot be kept
// there is tried like any other, so no call is dropped without having been made.
const giveUpAfter = 3

// sendAll delivers every save's calls and returns once each has answered or been given up on. Saves
// go out side by side, and the calls of one save in order.
//
// An error means some call may not have been made, because the context ended or the call could not be
// read back, and the caller must not move the slot past these changes.
func (s *sender) sendAll(ctx context.Context, owed []orderedCalls) error {
	slots := make(chan struct{}, max(s.workers, 1))
	errs := make([]error, len(owed))
	var wg sync.WaitGroup
	for i, calls := range owed {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			errs[i] = s.sendSeries(ctx, calls)
		}()
	}
	wg.Wait()
	return errors.Join(append(errs, ctx.Err())...)
}

// sendSeries makes one save's calls in order. A call that gives up does not stop the ones after it,
// until giveUpAfter in a row have.
func (s *sender) sendSeries(ctx context.Context, calls orderedCalls) error {
	missed := 0
	for i := range calls.count() {
		if ctx.Err() != nil {
			return nil
		}
		d, err := calls.delivery(i)
		if err != nil {
			return err
		}
		missed, _ = s.sendNext(ctx, d, missed)
	}
	return nil
}

// sendNext makes one call of a save, given how many before it in a row have given up, and returns that
// count with this call in it. settled is false for a call that was cut short, and for one that gave up
// and could not be kept.
func (s *sender) sendNext(ctx context.Context, d Delivery, missed int) (after int, settled bool) {
	if missed >= giveUpAfter && s.keepUntried(ctx, d) {
		return missed, true
	}
	answered, settled := s.sendOne(ctx, d)
	if answered {
		return 0, true
	}
	return missed + 1, settled
}

func deliveryLog(d Delivery) *logrus.Entry {
	return Log().WithFields(logrus.Fields{
		"event":       d.Event,
		"function":    d.Function,
		"delivery_id": d.DeliveryID,
	})
}

// sendOne calls one hook, retrying while it does not answer, and reports whether it did, and whether the
// call is settled: answered, or given up on with nothing more to be done for it.
func (s *sender) sendOne(ctx context.Context, d Delivery) (answered, settled bool) {
	log := deliveryLog(d)
	var reason string
	for attempt := 0; attempt < s.attempts; attempt++ {
		if attempt > 0 && !sleep(ctx, s.backoff(attempt-1)) {
			return false, false
		}
		var done bool
		if reason, done = attemptOnce(ctx, s.call, s.resolve, d, log); done {
			return true, true
		}
		log.WithFields(logrus.Fields{"attempt": attempt + 1, "reason": reason}).Warn("after hook did not answer")
	}
	if ctx.Err() != nil {
		return false, false
	}
	return false, s.giveUp(ctx, d, s.attempts, reason)
}

// keepUntried keeps a delivery that was never made as a dead letter, and reports whether it could.
func (s *sender) keepUntried(ctx context.Context, d Delivery) bool {
	if s.dead == nil {
		return false
	}
	reason := fmt.Sprintf("not tried: the %d calls before it in this save did not answer", giveUpAfter)
	if err := s.keep(ctx, d, 0, reason); err != nil {
		deliveryLog(d).WithError(err).Warn("an untried delivery could not be kept as a dead letter, so it is sent")
		return false
	}
	deliveryLog(d).WithField("reason", reason).Error("the delivery is kept as a dead letter and can be replayed")
	return true
}

// keep saves one dead letter, even when the delivery's own context has ended.
func (s *sender) keep(ctx context.Context, d Delivery, attempts int, reason string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deadLetterWrite)
	defer cancel()
	return s.dead.Save(ctx, newDeadLetter(d, attempts, reason))
}

// giveUp keeps a delivery whose attempts ran out as a dead letter, so the slot can move on without
// losing it. It reports false when the store failed, which loses the delivery unless the caller has it
// stored. A store that will never take this one, such as for a character Postgres cannot hold, is not a
// reason to try again.
func (s *sender) giveUp(ctx context.Context, d Delivery, attempts int, reason string) bool {
	log := deliveryLog(d).WithFields(logrus.Fields{"attempts": attempts, "reason": reason})
	if s.dead == nil {
		log.Error("after hook gave up; this change was not delivered")
		return true
	}
	if err := s.keep(ctx, d, attempts, reason); err != nil {
		log.WithError(err).Error("after hook gave up and the dead letter could not be saved; this change was not delivered")
		var refused *pgconn.PgError
		return errors.As(err, &refused) && strings.HasPrefix(refused.Code, "22")
	}
	log.Error("after hook gave up; the delivery is kept as a dead letter and can be replayed")
	return true
}

// attemptOnce makes one call. done is true when the hook answered, whatever it said.
func attemptOnce(ctx context.Context, call caller, resolve func(string) (string, error), d Delivery, log *logrus.Entry) (string, bool) {
	url, err := resolve(d.Function)
	if err != nil {
		return fmt.Sprintf("resolving the function: %v", err), false
	}
	// The limit is enforced here as well as by the dispatcher, so a caller that ignores it still
	// cannot hold a worker past it.
	limit := d.View.TimeoutOr(AfterHookTimeout)
	callCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	outcome := call.Call(callCtx, url, d.Event, d.View, d.Body, d.Depth)
	if ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		outcome = modelhooks.Outcome{Kind: modelhooks.OutcomeUnavailable, Reason: fmt.Sprintf("timed out after %dms", limit.Milliseconds())}
	}
	switch outcome.Kind {
	case modelhooks.OutcomeUnavailable:
		return outcome.Reason, false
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
