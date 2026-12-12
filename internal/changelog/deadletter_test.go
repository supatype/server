package changelog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/supatype/server/internal/modelhooks"
)

// memStore is a DeadLetterStore in memory, with the same keying as the table: one entry per
// delivery id and function.
type memStore struct {
	mu      sync.Mutex
	next    int64
	letters []DeadLetter
	saveErr error
}

func (m *memStore) Save(_ context.Context, d DeadLetter) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.saveErr != nil {
		return m.saveErr
	}
	for i, l := range m.letters {
		if l.DeliveryID == d.DeliveryID && l.Function == d.Function {
			m.letters[i].Attempts += d.Attempts
			m.letters[i].LastError = d.LastError
			return nil
		}
	}
	m.next++
	d.ID = m.next
	m.letters = append(m.letters, d)
	return nil
}

func (m *memStore) List(_ context.Context, f ListFilter) ([]DeadLetter, error) {
	return m.pick(Selector{Function: f.Function}, f.bounded().Limit, f.After), nil
}

func (m *memStore) Select(_ context.Context, s Selector, limit int) ([]DeadLetter, error) {
	return m.pick(s, limit, 0), nil
}

func (m *memStore) pick(s Selector, limit int, after int64) []DeadLetter {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []DeadLetter
	for _, l := range m.letters {
		if l.ID > after && matches(l, s) && len(out) < limit {
			out = append(out, l)
		}
	}
	return out
}

func matches(l DeadLetter, s Selector) bool {
	if s.Function != "" && l.Function != s.Function {
		return false
	}
	if len(s.IDs) == 0 {
		return true
	}
	for _, id := range s.IDs {
		if id == l.ID {
			return true
		}
	}
	return false
}

func (m *memStore) RecordFailure(_ context.Context, id int64, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.letters {
		if m.letters[i].ID == id {
			m.letters[i].Attempts++
			m.letters[i].LastError = reason
		}
	}
	return nil
}

func (m *memStore) Delete(_ context.Context, s Selector) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var kept []DeadLetter
	var n int64
	for _, l := range m.letters {
		if matches(l, s) {
			n++
			continue
		}
		kept = append(kept, l)
	}
	m.letters = kept
	return n, nil
}

func (m *memStore) all() []DeadLetter {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]DeadLetter(nil), m.letters...)
}

func downCaller(function string) *scriptedCaller {
	down := make([]modelhooks.OutcomeKind, 20)
	for i := range down {
		down[i] = modelhooks.OutcomeUnavailable
	}
	return &scriptedCaller{script: map[string][]modelhooks.OutcomeKind{function: down}}
}

func sampleDelivery(function, id string) Delivery {
	return Delivery{
		Event: modelhooks.EventAfterChange, Function: function, DeliveryID: id, Depth: 1,
		Schema: "public", Table: "orders", Operation: "insert",
		RowKeys: json.RawMessage(`[{"id":1}]`),
		Body:    []byte(`{"table":"orders","deliveryId":"` + id + `"}`),
	}
}

func TestSenderSavesADeliveryWhoseRetriesRanOut(t *testing.T) {
	store := &memStore{}
	s := testSender(downCaller("down"), 1)
	s.dead = store
	if err := s.sendAll(context.Background(), []Delivery{sampleDelivery("down", "0/1:public.orders:insert")}); err != nil {
		t.Fatal(err)
	}
	got := store.all()
	if len(got) != 1 {
		t.Fatalf("want one dead letter, got %d", len(got))
	}
	l := got[0]
	if l.Attempts != 3 || l.Function != "down" || l.Table != "orders" || l.DeliveryID != "0/1:public.orders:insert" {
		t.Fatalf("unexpected dead letter: %+v", l)
	}
	if string(l.Payload) != string(sampleDelivery("down", l.DeliveryID).Body) {
		t.Fatalf("the payload must be kept to replay it, got %s", l.Payload)
	}
}

func TestSenderDoesNotSaveWhatTheHookAnswered(t *testing.T) {
	store := &memStore{}
	c := &scriptedCaller{script: map[string][]modelhooks.OutcomeKind{"no": {modelhooks.OutcomeReject}}}
	s := testSender(c, 1)
	s.dead = store
	if err := s.sendAll(context.Background(), []Delivery{sampleDelivery("no", "a"), sampleDelivery("fine", "b")}); err != nil {
		t.Fatal(err)
	}
	if n := len(store.all()); n != 0 {
		t.Fatalf("an answer, even a 4xx, is not a dead letter; got %d", n)
	}
}

func TestSenderKeepsGoingWhenTheStoreFails(t *testing.T) {
	store := &memStore{saveErr: errors.New("relation does not exist")}
	s := testSender(downCaller("down"), 1)
	s.dead = store
	if err := s.sendAll(context.Background(), []Delivery{sampleDelivery("down", "a")}); err != nil {
		t.Fatalf("a store that fails must not stop the slot moving: %v", err)
	}
}

func TestSenderDoesNotSaveWhenShutdownCutItShort(t *testing.T) {
	store := &memStore{}
	s := testSender(downCaller("down"), 1)
	s.dead = store
	s.backoff = func(int) time.Duration { return time.Hour }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.sendAll(ctx, []Delivery{sampleDelivery("down", "a")}); err == nil {
		t.Fatal("a shutdown mid-retry must be reported")
	}
	if n := len(store.all()); n != 0 {
		t.Fatalf("a delivery cut short has not given up; got %d dead letters", n)
	}
}

// hangingCaller never answers until its context ends, and returns as though the hook proceeded.
type hangingCaller struct{ limits chan time.Duration }

func (h *hangingCaller) Call(ctx context.Context, _, _ string, cfg modelhooks.HookConfigView, _ []byte, _ int) modelhooks.Outcome {
	h.limits <- cfg.Timeout()
	<-ctx.Done()
	return modelhooks.Outcome{Kind: modelhooks.OutcomeProceed}
}

func TestATimeoutCountsAsAFailedAttempt(t *testing.T) {
	store := &memStore{}
	c := &hangingCaller{limits: make(chan time.Duration, 8)}
	s := testSender(c, 1)
	s.attempts, s.dead = 2, store
	d := sampleDelivery("slow", "a")
	d.View = modelhooks.HookConfigView{TimeoutMs: 20}
	started := time.Now()
	if err := s.sendAll(context.Background(), []Delivery{d}); err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > 5*time.Second {
		t.Fatal("the call was not cut off at its limit")
	}
	got := store.all()
	if len(got) != 1 || got[0].Attempts != 2 || !strings.Contains(got[0].LastError, "timed out after 20ms") {
		t.Fatalf("want one dead letter after two timed out attempts, got %+v", got)
	}
}

func TestAHookWithNoTimeoutGetsTheAfterHookDefault(t *testing.T) {
	c := &hangingCaller{limits: make(chan time.Duration, 1)}
	s := testSender(c, 1)
	s.attempts = 1
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_ = s.sendAll(ctx, []Delivery{sampleDelivery("fn", "a")})
	if got := <-c.limits; got != AfterHookTimeout {
		t.Fatalf("want the default %s, got %s", AfterHookTimeout, got)
	}
}

func TestAnOversizePayloadIsRecordedWithoutIt(t *testing.T) {
	d := sampleDelivery("fn", "a")
	d.Body = []byte(strings.Repeat("x", MaxStoredPayload+1))
	l := newDeadLetter(d, 5, "boom")
	if l.Payload != nil || !l.PayloadDropped || l.PayloadBytes != MaxStoredPayload+1 {
		t.Fatalf("an oversize payload must not be kept: %+v", l)
	}
	if got := newDeadLetter(d, 5, strings.Repeat("é", maxStoredError)); len(got.LastError) > maxStoredError {
		t.Fatalf("the error must be bounded, got %d bytes", len(got.LastError))
	}
}

// replayRig is a service over a store holding dead letters for one function.
func replayRig(t *testing.T, c caller, ids ...string) (*DeadLetters, *memStore) {
	t.Helper()
	store := &memStore{}
	for _, id := range ids {
		if err := store.Save(context.Background(), newDeadLetter(sampleDelivery("fn", id), 5, "was down")); err != nil {
			t.Fatal(err)
		}
	}
	return NewDeadLetters(store, c, func(f string) (string, error) { return f, nil }, nil), store
}

func TestReplayRemovesWhatTheHookAnswers(t *testing.T) {
	var bodies []string
	c := &recordingCaller{onCall: func(b []byte) { bodies = append(bodies, string(b)) }}
	svc, store := replayRig(t, c, "d1", "d2")
	report, err := svc.Replay(context.Background(), Selector{Function: "fn"})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Results) != 2 || report.Results[0].Status != ReplayDone || report.More {
		t.Fatalf("unexpected report: %+v", report)
	}
	if n := len(store.all()); n != 0 {
		t.Fatalf("answered dead letters must be removed, %d left", n)
	}
	if !strings.Contains(bodies[0], `"deliveryId":"d1"`) {
		t.Fatalf("the replay must carry the original delivery id, sent %s", bodies[0])
	}
}

func TestReplayKeepsWhatStillFailsAndCountsTheAttempt(t *testing.T) {
	svc, store := replayRig(t, downCaller("fn"), "d1")
	report, err := svc.Replay(context.Background(), Selector{IDs: []int64{1}})
	if err != nil {
		t.Fatal(err)
	}
	if report.Results[0].Status != ReplayFailed {
		t.Fatalf("want failed, got %+v", report.Results[0])
	}
	got := store.all()
	if len(got) != 1 || got[0].Attempts != 6 {
		t.Fatalf("the dead letter stays with one more attempt (5 then 6), got %+v", got)
	}
}

func TestReplayOnlyTouchesTheSelection(t *testing.T) {
	svc, store := replayRig(t, &recordingCaller{}, "d1", "d2", "d3")
	if _, err := svc.Replay(context.Background(), Selector{IDs: []int64{2}}); err != nil {
		t.Fatal(err)
	}
	if got := store.all(); len(got) != 2 || got[0].DeliveryID != "d1" || got[1].DeliveryID != "d3" {
		t.Fatalf("only id 2 should go, got %+v", got)
	}
}

func TestReplaySkipsAPayloadThatWasNotKept(t *testing.T) {
	svc, store := replayRig(t, &recordingCaller{})
	d := sampleDelivery("fn", "big")
	d.Body = []byte(strings.Repeat("x", MaxStoredPayload+1))
	if err := store.Save(context.Background(), newDeadLetter(d, 5, "down")); err != nil {
		t.Fatal(err)
	}
	report, err := svc.Replay(context.Background(), Selector{Function: "fn"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Results[0].Status != ReplaySkipped || len(store.all()) != 1 {
		t.Fatalf("an unreplayable entry is skipped and kept: %+v", report)
	}
}

func TestReplayIsBoundedPerRequest(t *testing.T) {
	var ids []string
	for i := 0; i < MaxReplayBatch+5; i++ {
		ids = append(ids, fmt.Sprintf("d%d", i))
	}
	svc, store := replayRig(t, &recordingCaller{}, ids...)
	report, err := svc.Replay(context.Background(), Selector{Function: "fn"})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Results) != MaxReplayBatch || !report.More || len(store.all()) != 5 {
		t.Fatalf("want %d replayed and more to do, got %d, more=%v, left=%d", MaxReplayBatch, len(report.Results), report.More, len(store.all()))
	}
}

func TestReplayAndDiscardRefuseAnEmptySelector(t *testing.T) {
	svc, store := replayRig(t, &recordingCaller{}, "d1")
	if _, err := svc.Replay(context.Background(), Selector{}); !errors.Is(err, ErrNoSelector) {
		t.Fatalf("replay: %v", err)
	}
	if _, err := svc.Discard(context.Background(), Selector{}); !errors.Is(err, ErrNoSelector) {
		t.Fatalf("discard: %v", err)
	}
	if len(store.all()) != 1 {
		t.Fatal("nothing may be removed without a selector")
	}
}

func TestDiscardRemovesTheSelection(t *testing.T) {
	svc, store := replayRig(t, &recordingCaller{}, "d1", "d2")
	n, err := svc.Discard(context.Background(), Selector{Function: "fn"})
	if err != nil || n != 2 || len(store.all()) != 0 {
		t.Fatalf("discarded %d, err %v, left %d", n, err, len(store.all()))
	}
}

func TestReplayUsesTheHooksCurrentTimeout(t *testing.T) {
	c := &hangingCaller{limits: make(chan time.Duration, 1)}
	svc, _ := replayRig(t, c, "d1")
	svc.timeout = func(table, event string) int { return 45000 }
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _ = svc.Replay(ctx, Selector{Function: "fn"})
	if got := <-c.limits; got != 45*time.Second {
		t.Fatalf("a hook given more time since must get it on replay, got %s", got)
	}
}

func TestListIsOrderedAndBounded(t *testing.T) {
	var ids []string
	for i := 0; i < MaxListLimit+10; i++ {
		ids = append(ids, fmt.Sprintf("d%d", i))
	}
	svc, _ := replayRig(t, &recordingCaller{}, ids...)
	page, err := svc.List(context.Background(), ListFilter{Limit: 100000})
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != MaxListLimit || page[0].ID != 1 || page[1].ID != 2 {
		t.Fatalf("want %d oldest first, got %d", MaxListLimit, len(page))
	}
	next, _ := svc.List(context.Background(), ListFilter{After: page[len(page)-1].ID})
	if len(next) != 10 || next[0].ID != int64(MaxListLimit+1) {
		t.Fatalf("the next page continues after the last id, got %d", len(next))
	}
}
