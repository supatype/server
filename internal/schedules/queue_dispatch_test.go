package schedules

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"
)

func TestAQueueIsEmptiedInBatchesAndEachRunIsRecorded(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1", "0:2", "0:3")
	r.fns.answer["email-fn"] = `{"ack":["0:1","0:3"],"dead":[{"id":"0:2"}]}`
	r.step()

	calls := r.fns.made()
	if len(calls) != 2 || calls[0].Job != "queue:email" || calls[0].Function != "email-fn" || calls[0].Timeout != 5*time.Second {
		t.Fatalf("calls = %+v", calls)
	}
	want := `{"queue":"email","messages":[{"id":"0:1","attempt":1,"message":{"n":1},"sentAt":"0001-01-01T00:00:00Z"},{"id":"0:2","attempt":1,"message":{"n":1},"sentAt":"0001-01-01T00:00:00Z"}]}`
	if string(calls[0].Body) != want {
		t.Errorf("body = %s", calls[0].Body)
	}
	if r.store.receives["email"] != 3 {
		t.Errorf("%d receives, want 3: two batches and the empty one", r.store.receives["email"])
	}
	if !reflect.DeepEqual(r.runs.started, []string{"queue:email:queue", "queue:email:queue"}) {
		t.Fatalf("runs = %v", r.runs.started)
	}
	first := r.runs.finished[0].res
	wantDetail := &RunDetail{IDs: []string{"0:1", "0:2"}, Acked: 1, Dead: 1}
	if first.Outcome != OutcomeOK || !reflect.DeepEqual(first.Detail, wantDetail) {
		t.Errorf("first run = %+v detail %+v", first, first.Detail)
	}
}

func TestAnEmptyReceiveMakesNoRun(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.step()
	if len(r.fns.made()) != 0 || len(r.runs.started) != 0 || r.store.receives["email"] != 1 {
		t.Errorf("calls %v runs %v receives %d", r.fns.made(), r.runs.started, r.store.receives["email"])
	}
}

func TestCountsAreOfWhatSettleApplied(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1", "0:2")
	r.fns.answer["email-fn"] = `{"ack":["0:1","0:2"]}`
	r.store.unsettled = []Unsettled{{ID: "0:2", Error: "this member does not hold the record"}}
	r.step()
	got := r.runs.finished[0].res.Detail
	if got == nil || got.Acked != 1 || len(got.IDs) != 2 {
		t.Errorf("detail = %+v", got)
	}
}

func TestAFailedSettleIsRetriedAndTheFunctionIsNotCalledAgain(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1", "0:2", "0:3")
	r.fns.answer["email-fn"] = `{"ack":["0:1","0:2"]}`
	r.store.settleErr = []error{errAway, errAway, errAway}
	r.step()

	if len(r.fns.made()) != 1 || len(r.store.settles) != 3 {
		t.Fatalf("%d calls and %d settles, want 1 and 3", len(r.fns.made()), len(r.store.settles))
	}
	res := r.runs.finished[0].res
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "settle") || res.Detail.Acked != 0 {
		t.Errorf("run = %+v detail %+v", res, res.Detail)
	}
}

func TestASettleThatRecoversAppliesTheBatch(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1")
	r.fns.answer["email-fn"] = `{"ack":["0:1"]}`
	r.store.settleErr = []error{errAway}
	r.step()
	if res := r.runs.finished[0].res; res.Outcome != OutcomeOK || res.Detail.Acked != 1 {
		t.Errorf("run = %+v detail %+v", res, res.Detail)
	}
}

func TestAnAfterTheDatabaseRefusesIsDroppedRatherThanLosingTheBatch(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1", "0:2")
	r.fns.answer["email-fn"] = `{"ack":["0:1"],"retry":[{"id":"0:2","after":"soon"}]}`
	r.store.settleErr = []error{&pgconn.PgError{Code: "22007"}}
	r.step()
	if len(r.store.settles) != 2 || r.store.settles[1][1].After != "" {
		t.Fatalf("settles = %+v", r.store.settles)
	}
	if res := r.runs.finished[0].res; res.Outcome != OutcomeOK || res.Detail.Retried != 1 {
		t.Errorf("run = %+v detail %+v", res, res.Detail)
	}
}

func TestALongCallRenewsItsMessagesAndStopsWhenItEnds(t *testing.T) {
	q := queueNamed("email")
	q.Visibility = 20 * time.Millisecond
	r := newQueueRig(t, q)
	r.store.put("email", "0:1")
	block := make(chan struct{})
	r.fns.block["email-fn"] = block
	r.d.step(context.Background())
	renewals := func() (n int) { r.store.set(func() { n = r.store.renewals }); return }
	eventually(t, "two renewals", func() bool { return renewals() >= 2 })
	close(block)
	r.d.passes.Wait()
	after := renewals()
	time.Sleep(50 * time.Millisecond)
	if renewals() != after {
		t.Errorf("renewed again after the call ended")
	}
}

func TestASlowQueueDoesNotHoldUpAnother(t *testing.T) {
	r := newQueueRig(t, queueNamed("slow"), queueNamed("fast"))
	r.store.put("slow", "0:1")
	r.store.put("fast", "0:2")
	block := make(chan struct{})
	r.fns.block["slow-fn"] = block
	r.d.step(context.Background())
	eventually(t, "the fast queue settled", func() bool {
		var n int
		r.store.set(func() { n = len(r.store.settles) })
		return n == 1 && len(r.fns.made()) == 2
	})
	r.store.put("slow", "0:3")
	r.d.step(context.Background())
	if n := len(r.fns.made()); n != 2 {
		t.Errorf("%d calls, want one batch at a time per queue", n)
	}
	close(block)
	r.d.passes.Wait()
	if n := len(r.fns.made()); n != 3 {
		t.Errorf("%d calls, want the message that arrived during the batch worked after it", n)
	}
}

func TestAReplicaThatDoesNotLeadReadsNothing(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1")
	r.lead.setAlive(false)
	r.step()
	if len(r.fns.made()) != 0 || r.store.receives["email"] != 0 {
		t.Errorf("a follower dispatched")
	}
}

func TestLosingTheLeadershipStopsReceivingLetsTheBatchFinishAndReleases(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1", "0:2", "0:3")
	r.fns.answer["email-fn"] = `{"ack":["0:1","0:2"]}`
	block := make(chan struct{})
	r.fns.block["email-fn"] = block
	r.d.step(context.Background())
	eventually(t, "the call started", func() bool { return len(r.fns.made()) == 1 })
	r.lead.setAlive(false)
	close(block)
	r.d.passes.Wait()
	if r.store.receives["email"] != 1 || len(r.store.settles) != 1 || len(r.store.released) != 1 {
		t.Errorf("receives %d settles %d released %v", r.store.receives["email"], len(r.store.settles), r.store.released)
	}
}

func TestShutdownWaitsForTheBatchThenReleases(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1")
	r.fns.answer["email-fn"] = `{"ack":["0:1"]}`
	block := make(chan struct{})
	r.fns.block["email-fn"] = block
	r.d.step(context.Background())
	eventually(t, "the call started", func() bool { return len(r.fns.made()) == 1 })
	stopped := make(chan struct{})
	go func() { r.d.stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stopped while the batch was running")
	case <-time.After(20 * time.Millisecond):
	}
	close(block)
	<-stopped
	if len(r.store.settles) != 1 || len(r.store.released) != 1 {
		t.Errorf("settles %d released %v", len(r.store.settles), r.store.released)
	}
}

func TestABatchStillRunningAfterTheGraceIsReleasedNotSettled(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.d.grace = 20 * time.Millisecond
	r.store.put("email", "0:1")
	r.fns.block["email-fn"] = make(chan struct{})
	r.d.step(context.Background())
	eventually(t, "the call started", func() bool { return len(r.fns.made()) == 1 })
	r.d.stop()
	if len(r.store.settles) != 0 || len(r.store.released) != 1 || len(r.runs.finished) != 1 {
		t.Errorf("settles %d released %v runs %d", len(r.store.settles), r.store.released, len(r.runs.finished))
	}
}

func TestAQueueRemovedFromTheConfigIsDropped(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.step()
	r.store.queues = nil
	r.clock.Advance(time.Minute)
	r.store.put("email", "0:1")
	r.step()
	if r.store.receives["email"] != 1 || len(r.fns.made()) != 0 {
		t.Errorf("receives %d calls %d", r.store.receives["email"], len(r.fns.made()))
	}
}

func TestNoQueuesIsSilentAndAFailingReadIsSaidOnce(t *testing.T) {
	r := newQueueRig(t)
	r.step()
	if len(r.logs.AllEntries()) != 0 {
		t.Fatalf("no queues logged %d entries", len(r.logs.AllEntries()))
	}
	r.store.listErr = errAway
	for range 3 {
		r.clock.Advance(time.Minute)
		r.step()
	}
	if n := len(r.logs.AllEntries()); n != 1 || r.logs.LastEntry().Level != logrus.ErrorLevel {
		t.Errorf("%d entries", n)
	}
}

func TestAFunctionThatCannotBeCalledLeavesTheMessagesWaiting(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1")
	r.fns.ready = errAway
	r.step()
	r.step()
	if r.store.receives["email"] != 0 || len(r.logs.AllEntries()) != 1 {
		t.Errorf("receives %d logs %d", r.store.receives["email"], len(r.logs.AllEntries()))
	}
}

// fakeNotifier hands each listen session to the test.
type fakeNotifier struct{ sessions chan *session }

type session struct {
	notify func(string)
	end    chan error
}

func (f *fakeNotifier) Listen(ctx context.Context, connected func(), notified func(string)) error {
	s := &session{notify: notified, end: make(chan error)}
	connected()
	f.sessions <- s
	select {
	case err := <-s.end:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestANotificationWakesItsQueueAndALostConnectionIsOpenedAgain(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	n := &fakeNotifier{sessions: make(chan *session, 4)}
	r.d.notifier = n
	r.d.reconnectMin = time.Millisecond
	// Not r.step: waiting on the passes while the listener starts them is not how they are waited on.
	r.d.step(context.Background())
	first := <-n.sessions
	calls := func(want int) func() bool { return func() bool { return len(r.fns.made()) == want } }

	r.store.put("email", "0:1")
	first.notify("public.email_q")
	first.notify("queues.other_q")
	first.notify("queues.email_q")
	eventually(t, "the notified queue was worked", calls(1))

	first.end <- errAway
	second := <-n.sessions
	r.store.put("email", "0:2")
	second.notify("queues.email_q")
	eventually(t, "worked after reconnecting", calls(2))
	r.d.stop()
}
