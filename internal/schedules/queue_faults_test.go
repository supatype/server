package schedules

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

// unreachedRig is a queue of one-message batches whose worker cannot be reached.
func unreachedRig(t *testing.T, ids ...string) *queueRig {
	t.Helper()
	q := queueNamed("email")
	q.Handler.Batch = 1
	r := newQueueRig(t, q)
	r.store.put("email", ids...)
	r.fns.result = Result{Outcome: OutcomeUnavailable, Reason: "connection refused", Unreached: true}
	r.fns.probe = errAway
	return r
}

func errorsLogged(r *queueRig, text string) int {
	n := 0
	for _, e := range r.logs.AllEntries() {
		if e.Level == logrus.ErrorLevel && strings.Contains(e.Message, text) {
			n++
		}
	}
	return n
}

func TestAnUnreachableWorkerIsProbedWithBackoffBeforeMoreIsReceived(t *testing.T) {
	r := unreachedRig(t, "0:1", "0:2", "0:3")
	r.step()
	if r.store.receives["email"] != 1 || len(r.store.settles) != 0 || len(r.store.released) == 0 {
		t.Fatalf("receives %d settles %d released %v", r.store.receives["email"], len(r.store.settles), r.store.released)
	}
	r.step()
	if r.fns.probed() != 0 {
		t.Fatalf("probed %d times before the wait was over", r.fns.probed())
	}
	for _, wait := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		r.clock.Advance(wait*time.Second - time.Millisecond)
		before := r.fns.probed()
		r.step()
		if r.fns.probed() != before {
			t.Fatalf("probed before %ds had passed", wait)
		}
		r.clock.Advance(time.Millisecond)
		r.step()
		if r.fns.probed() != before+1 {
			t.Fatalf("no probe after %ds", wait)
		}
	}
	if r.store.receives["email"] != 1 || errorsLogged(r, "cannot be called") != 1 || len(r.runs.finished) != 1 {
		t.Errorf("receives %d errors %d runs %d", r.store.receives["email"],
			errorsLogged(r, "cannot be called"), len(r.runs.finished))
	}
	r.fns.set(func() { r.fns.probe, r.fns.result = nil, Result{Outcome: OutcomeOK} })
	r.clock.Advance(30 * time.Second)
	r.step()
	if len(r.fns.made()) != 3 {
		t.Errorf("%d calls after the worker came back, want 3", len(r.fns.made()))
	}
}

func TestAFunctionKnownUncallableBeforeReceivingShowsAsARun(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.fns.ready, r.fns.probe = errAway, errAway
	r.step()
	r.clock.Advance(time.Minute)
	r.step()
	if len(r.runs.finished) != 1 || r.runs.finished[0].res.Outcome != OutcomeUnavailable {
		t.Fatalf("runs = %+v", r.runs.finished)
	}
}

func TestAWorkerThatHasNoSuchFunctionReleasesTheBatch(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1")
	r.fns.result, r.fns.probe = Result{Outcome: OutcomeRejected, Status: 404}, errAway
	r.step()
	if len(r.store.settles) != 0 || len(r.store.released) == 0 {
		t.Errorf("settles %d released %v", len(r.store.settles), r.store.released)
	}
}

func TestA404FromTheFunctionItselfIsAFailedAttempt(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1")
	r.fns.result = Result{Outcome: OutcomeRejected, Status: 404}
	r.step()
	if len(r.store.settles) != 1 || r.store.settles[0][0].Kind != kindRetry {
		t.Errorf("settles = %+v", r.store.settles)
	}
}

func TestABatchReceivedWhileStoppingIsInvoked(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1", "0:2", "0:3")
	r.fns.answer["email-fn"] = `{"ack":["0:1","0:2"]}`
	r.store.onReceive = func() {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		r.d.stopping = true
	}
	r.step()
	r.d.stop()
	if len(r.fns.made()) != 1 || len(r.store.settles) != 1 || r.store.receives["email"] != 1 {
		t.Errorf("calls %d settles %d receives %d", len(r.fns.made()), len(r.store.settles), r.store.receives["email"])
	}
}

// failingFirst fails the first n settles of the kind asked for.
func failingFirst(renewals bool, n int32, err error) (func([]Ack) error, *atomic.Int32) {
	var tried atomic.Int32
	return func(acks []Ack) error {
		if (acks[0].Kind == kindRenew) != renewals {
			return nil
		}
		if tried.Add(1) <= n {
			return err
		}
		return nil
	}, &tried
}

// slowRig works one message whose function runs until the returned channel is closed.
func slowRig(t *testing.T, visibility time.Duration) (*queueRig, chan struct{}) {
	t.Helper()
	q := queueNamed("email")
	q.Visibility = visibility
	r := newQueueRig(t, q)
	r.store.put("email", "0:1")
	r.fns.answer["email-fn"] = `{"ack":["0:1"]}`
	block := make(chan struct{})
	r.fns.block["email-fn"] = block
	return r, block
}

func TestAFailedRenewalIsTriedAgainAtOnce(t *testing.T) {
	r, block := slowRig(t, 3*time.Second)
	hook, tried := failingFirst(true, 1, errAway)
	r.store.onSettle = hook
	r.d.step(context.Background())
	start := time.Now()
	eventually(t, "a second try", func() bool { return tried.Load() >= 2 })
	// A third of the visibility to the first try, and well under another third to the second.
	if took := time.Since(start); took > 1700*time.Millisecond {
		t.Errorf("the second try came after %s", took)
	}
	close(block)
	r.d.passes.Wait()
}

func TestRenewingGoesOnWhileASettleIsRetried(t *testing.T) {
	r, block := slowRig(t, 150*time.Millisecond)
	var renewedAfter atomic.Int32
	var failed atomic.Int32
	r.store.onSettle = func(acks []Ack) error {
		if acks[0].Kind == kindRenew {
			if failed.Load() > 0 {
				renewedAfter.Add(1)
			}
			return nil
		}
		if failed.Add(1) <= 6 {
			return errAway
		}
		return nil
	}
	r.d.settleDelays = []time.Duration{40 * time.Millisecond}
	close(block)
	r.step()
	if res := r.runs.finished[0].res; res.Outcome != OutcomeOK || renewedAfter.Load() == 0 {
		t.Errorf("run = %+v, %d renewals while settling", res, renewedAfter.Load())
	}
}

func TestASettleThatNeverWorksIsGivenUpAtTheDeadline(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1")
	var tried atomic.Int32
	r.store.onSettle = func([]Ack) error {
		tried.Add(1)
		r.clock.Advance(10 * time.Second)
		return errAway
	}
	r.step()
	res := r.runs.finished[0].res
	if res.Outcome != OutcomeError || tried.Load() != 6 {
		t.Errorf("run = %+v after %d tries", res, tried.Load())
	}
}

func TestARunWhoseAcksWereAllRefusedIsNotOK(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1")
	r.fns.answer["email-fn"] = `{"ack":["0:1"]}`
	r.store.unsettled = []Unsettled{{ID: "0:1", Error: "this member does not hold the record"}}
	r.step()
	if res := r.runs.finished[0].res; res.Outcome != OutcomeError || !strings.Contains(res.Reason, "no longer held") {
		t.Errorf("run = %+v", res)
	}
}

// sized puts one message of each size, in bytes, on the queue.
func sized(r *queueRig, sizes ...int) {
	for i, size := range sizes {
		body := `"` + strings.Repeat("x", size-2) + `"`
		r.store.waiting["email"] = append(r.store.waiting["email"],
			Message{ID: "0:" + string(rune('a'+i)), Attempt: 1, Message: json.RawMessage(body)})
	}
}

func sizedRig(t *testing.T, sizes ...int) *queueRig {
	t.Helper()
	q := queueNamed("email")
	q.Handler.Batch = 100
	r := newQueueRig(t, q)
	sized(r, sizes...)
	return r
}

// carried is how many bytes of messages one call was sent.
func carried(t *testing.T, call BatchCall) int {
	t.Helper()
	var body struct{ Messages []Message }
	if err := json.Unmarshal(call.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, m := range body.Messages {
		total += len(m.Message)
	}
	return total
}

func TestACallCarriesAtMostFourMegabytes(t *testing.T) {
	const mb = 1 << 20
	for name, sizes := range map[string][]int{
		"sent through queues.send": {mb, mb, mb, mb, mb, mb, mb, mb, mb, mb},
		"put in by SQL":            {3 * mb, 3 * mb, 3 * mb},
	} {
		t.Run(name, func(t *testing.T) {
			r := sizedRig(t, sizes...)
			r.step()
			sent := 0
			for _, call := range r.fns.made() {
				got := carried(t, call)
				if got > maxBatchBytes {
					t.Errorf("a call carried %d bytes", got)
				}
				sent += got
			}
			want := 0
			for _, s := range sizes {
				want += s
			}
			if sent != want {
				t.Errorf("sent %d of %d bytes", sent, want)
			}
		})
	}
}

func TestSmallMessagesStillFillABatch(t *testing.T) {
	r := sizedRig(t, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10)
	r.step()
	if len(r.fns.made()) != 1 {
		t.Errorf("%d calls, want 1", len(r.fns.made()))
	}
	for _, limit := range r.store.limits {
		if limit > maxBatchBytes/maxSentBytes {
			t.Errorf("asked for %d messages at once", limit)
		}
	}
}

func TestAMessageTooLargeForAnyCallIsDeadLettered(t *testing.T) {
	r := sizedRig(t, maxBatchBytes+1, 10)
	r.step()
	if len(r.fns.made()) != 1 || carried(t, r.fns.made()[0]) != 10 {
		t.Fatalf("calls = %d", len(r.fns.made()))
	}
	dead := r.store.settles[0]
	if len(dead) != 1 || dead[0].Kind != kindDead || dead[0].ID != "0:a" || dead[0].Reason == "" {
		t.Errorf("first settle = %+v", dead)
	}
}

func TestAnAfterThatIsNotADelayFailsOnlyItsOwnMessage(t *testing.T) {
	q := queueNamed("email")
	q.Hold, q.Handler.Batch = time.Hour, 3
	r := newQueueRig(t, q)
	r.store.put("email", "0:1", "0:2", "0:3")
	r.fns.answer["email-fn"] = `{"retry":[{"id":"0:1","after":"infinity"},` +
		`{"id":"0:2","after":"60 seconds"},{"id":"0:3","after":"999999 seconds"}]}`
	r.step()
	got := r.store.settles[0]
	if got[0].After != "" || got[1].After != "60 seconds" || got[2].After != "3600 seconds" {
		t.Errorf("acks = %+v", got)
	}
}
