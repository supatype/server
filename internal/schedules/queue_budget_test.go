package schedules

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

const mib = 1 << 20

func TestTheBudgetIsAnEighthOfWhatTheServerLeaves(t *testing.T) {
	for _, tc := range []struct {
		limit   int64
		limited bool
		want    int64
	}{
		{limit: 64 * mib, limited: true, want: maxBatchBytes},
		{limit: 128 * mib, limited: true, want: 12 * mib},
		{limit: 256 * mib, limited: true, want: 28 * mib},
		{limit: 16 * mib, limited: true, want: maxBatchBytes},
		{limit: 64 << 30, limited: true, want: maxQueueBytes},
		{want: maxQueueBytes},
	} {
		if got := budgetFor(tc.limit, tc.limited); got != tc.want {
			t.Errorf("%d (%v) = %d, want %d", tc.limit, tc.limited, got, tc.want)
		}
	}
}

// budgetRig is several queues, each with messages of size bytes, sharing budget bytes.
func budgetRig(t *testing.T, budget int64, each, size int, names ...string) (*queueRig, chan struct{}) {
	t.Helper()
	queues := make([]Queue, len(names))
	for i, name := range names {
		queues[i] = queueNamed(name)
		queues[i].Handler.Batch = 10
	}
	r := newQueueRig(t, queues...)
	r.d.memory = newByteBudget(budget)
	block := make(chan struct{})
	for _, name := range names {
		r.fns.block[name+"-fn"] = block
		for i := range each {
			body := `"` + strings.Repeat("x", size-2) + `"`
			r.store.waiting[name] = append(r.store.waiting[name],
				Message{ID: name + string(rune('a'+i)), Attempt: 1, Message: json.RawMessage(body)})
		}
	}
	return r, block
}

func received(r *queueRig) (queues, receives int) {
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	for _, n := range r.store.receives {
		queues++
		receives += n
	}
	return queues, receives
}

func TestQueuesShareOneByteBudgetAndAllAreWorked(t *testing.T) {
	r, block := budgetRig(t, maxBatchBytes, 4, mib, "a", "b", "c")
	r.d.step(context.Background())
	eventually(t, "one batch started", func() bool { return len(r.fns.made()) == 1 })
	time.Sleep(50 * time.Millisecond)
	if queues, _ := received(r); queues != 1 || len(r.fns.made()) != 1 {
		t.Fatalf("%d queues received and %d calls made while the budget was full", queues, len(r.fns.made()))
	}
	close(block)
	r.d.passes.Wait()
	if len(r.fns.made()) != 3 {
		t.Errorf("%d calls, want one a queue", len(r.fns.made()))
	}
}

func TestSmallBatchesGiveBackWhatTheyDoNotUse(t *testing.T) {
	r, block := budgetRig(t, 2*maxBatchBytes, 1, 100, "a", "b", "c", "d")
	r.d.step(context.Background())
	eventually(t, "all four at once", func() bool { return len(r.fns.made()) == 4 })
	close(block)
	r.d.passes.Wait()
}

func TestStoppingEndsAWaitForTheBudgetWithoutReceiving(t *testing.T) {
	r, block := budgetRig(t, maxBatchBytes, 4, mib, "a", "b")
	r.d.step(context.Background())
	eventually(t, "one batch started", func() bool { return len(r.fns.made()) == 1 })
	stopped := make(chan struct{})
	go func() { r.d.stop(); close(stopped) }()
	time.Sleep(50 * time.Millisecond)
	close(block)
	select {
	case <-stopped:
	case <-time.After(promptlyStopped):
		t.Fatal("stop did not return")
	}
	if queues, _ := received(r); queues != 1 {
		t.Errorf("%d queues received", queues)
	}
}

const promptlyStopped = 5 * time.Second

func TestAQueueThatHeldALargeMessageIsAskedForOneAtATime(t *testing.T) {
	r := sizedRig(t, 2*mib, 10, 10)
	r.step()
	r.store.limits = nil
	sized(r, 10, 10)
	r.step()
	if !reflect.DeepEqual(r.store.limits[:2], []int{1, 1}) {
		t.Errorf("asked for %v", r.store.limits)
	}
}

func TestTheBodySentSharesTheMessagesBytes(t *testing.T) {
	message := json.RawMessage(`{"n": 1}`)
	sent := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	body, err := batchBody("email", []Message{
		{ID: "0:1", Attempt: 2, Message: message, SentAt: sent}, {ID: "0:2", Attempt: 1, Message: json.RawMessage(`null`), SentAt: sent},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal(body.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, body.Bytes())
	}
	_ = json.Unmarshal([]byte(`{"queue":"email","messages":[
		{"id":"0:1","attempt":2,"message":{"n":1},"sentAt":"2026-12-27T10:00:00Z"},
		{"id":"0:2","attempt":1,"message":null,"sentAt":"2026-12-27T10:00:00Z"}]}`), &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("body = %s", body.Bytes())
	}
	shared := false
	for _, part := range body {
		shared = shared || (len(part) > 0 && &part[0] == &message[0])
	}
	if !shared {
		t.Error("the message was copied into the body")
	}
}

func TestABatchReceivedAsLeadershipDropsIsStillWorked(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1")
	r.fns.answer["email-fn"] = `{"ack":["0:1"]}`
	r.store.onReceive = func() { r.lead.setAlive(false) }
	r.step()
	if len(r.fns.made()) != 1 || len(r.store.settles) != 1 {
		t.Errorf("calls %d settles %d", len(r.fns.made()), len(r.store.settles))
	}
}

func TestASettleWhoseReplyWasLostIsRecordedAsWhatHappened(t *testing.T) {
	r := newQueueRig(t, queueNamed("email"))
	r.store.put("email", "0:1", "0:2")
	r.fns.answer["email-fn"] = `{"ack":["0:1"]}`
	r.store.settleErr = []error{errAway}
	r.store.unsettled = []Unsettled{{ID: "0:1", Error: notHeld}, {ID: "0:2", Error: notHeld}}
	r.step()
	res := r.runs.finished[0].res
	if res.Outcome != OutcomeOK || res.Detail.Acked != 1 || res.Detail.Retried != 1 {
		t.Errorf("run = %+v detail %+v", res, res.Detail)
	}
}
