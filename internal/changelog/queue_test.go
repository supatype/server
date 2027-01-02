package changelog

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/supatype/server/internal/modelhooks"
)

// memQueue is a queue store in memory whose calls fail as a test asks.
type memQueue struct {
	mu    sync.Mutex
	saves []*memSave
	// fail is taken one error at a time by the named operation.
	fail map[string][]error
	// lanesRead counts how often the lanes were read.
	lanesRead int
}

type memSave struct {
	queuedSave
	calls  []Delivery
	next   int
	missed int
}

func (m *memQueue) failing(op string) error {
	if errs := m.fail[op]; len(errs) > 0 {
		m.fail[op] = errs[1:]
		return errs[0]
	}
	return nil
}

func (m *memQueue) Lanes(context.Context) ([]laneState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lanesRead++
	var out []laneState
	for _, s := range m.saves {
		at, _ := ParseLSN(s.commitLSN)
		out = append(out, laneState{s.lane, s.next < len(s.calls), place{at, s.kind}})
	}
	return out, m.failing("lanes")
}

func (m *memQueue) Put(_ context.Context, save queuedSave, calls orderedCalls) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.failing("put"); err != nil {
		return err
	}
	for _, s := range m.saves {
		if s.key == save.key && s.lane == save.lane {
			return nil
		}
	}
	kept := &memSave{queuedSave: save}
	for i := range calls.count() {
		d, err := calls.delivery(i)
		if err != nil {
			return err
		}
		kept.calls = append(kept.calls, d)
	}
	m.saves = append(m.saves, kept)
	// A commit whose answer was lost: the save is there, and the caller is not told.
	return m.failing("commit")
}

func (m *memQueue) Next(_ context.Context, l lane) ([]*queuedCall, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.failing("next"); err != nil {
		return nil, err
	}
	for i, s := range m.saves {
		if s.lane == l && s.next < len(s.calls) {
			c := &queuedCall{saveID: int64(i), part: s.next, missed: s.missed, Delivery: s.calls[s.next]}
			if string(c.Body) == "damaged" {
				c.unreadable = errors.New("damaged")
			}
			return []*queuedCall{c}, nil
		}
	}
	return nil, nil
}

func (m *memQueue) Done(_ context.Context, c *queuedCall, missed int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.failing("done"); err != nil {
		return err
	}
	m.saves[c.saveID].next, m.saves[c.saveID].missed = c.part+1, missed
	return nil
}

func (m *memQueue) Prune(context.Context, string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.failing("prune")
}

func (m *memQueue) Backlog(context.Context) (Backlog, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b Backlog
	for _, s := range m.saves {
		if left := len(s.calls) - s.next; left > 0 {
			b.Saves, b.Calls = b.Saves+1, b.Calls+int64(left)
		}
	}
	return b, m.failing("backlog")
}

// heldCaller notes the order calls come in, and can hold them.
type heldCaller struct {
	mu   sync.Mutex
	ids  []string
	hold chan struct{}
	// down answers nothing, as a function that is not running does.
	down bool
	// limits are the timeouts the calls were given.
	limits []int
}

func (o *heldCaller) Call(ctx context.Context, _, _ string, view modelhooks.HookConfigView, body []byte, _ int) modelhooks.Outcome {
	o.mu.Lock()
	o.ids = append(o.ids, string(body))
	o.limits = append(o.limits, view.TimeoutMs)
	o.mu.Unlock()
	if o.hold != nil {
		select {
		case <-o.hold:
		case <-ctx.Done():
			return modelhooks.Outcome{Kind: modelhooks.OutcomeUnavailable}
		}
	}
	if o.down {
		return modelhooks.Outcome{Kind: modelhooks.OutcomeUnavailable, Reason: "down"}
	}
	return modelhooks.Outcome{Kind: modelhooks.OutcomeProceed}
}

func (o *heldCaller) sent() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.ids...)
}

func bodies(ids ...string) deliveryRun {
	out := make(deliveryRun, len(ids))
	for i, id := range ids {
		out[i] = Delivery{DeliveryID: id, Function: "index-post", Table: "posts", Event: modelhooks.EventAfterChange, Body: []byte(id)}
	}
	return out
}

var posts = lane{"public", "posts", "index-post"}

// lastLSN is the commit position last given out, so each save of a test commits after the ones before.
var lastLSN atomic.Int64

// seriesOf is the saves of posts a batch owes, one for each count of rows, at a row a call.
func seriesOf(t *testing.T, skip bool, rows ...int) []*series {
	t.Helper()
	b := withRowsPerCall(1)
	hook := b.hooks["posts"][modelhooks.EventAfterChange]
	hook.SkipLargeSaves = skip
	b.hooks["posts"][modelhooks.EventAfterChange] = hook
	var txns []stubTxn
	for _, n := range rows {
		txns = append(txns, stubTxn{lsn: nextLSN(), changes: inserts(n, 1)})
	}
	return seriesFrom(t, b, txns...)
}

// seriesFrom is the saves the transactions owe under a builder's hooks.
func seriesFrom(t *testing.T, b builder, txns ...stubTxn) []*series {
	t.Helper()
	calls := newSpool()
	t.Cleanup(calls.close)
	owed, err := b.series(context.Background(), batchOf(t, txns...), nil, calls)
	if err != nil {
		t.Fatal(err)
	}
	return owed
}

func nextLSN() string { return fmt.Sprintf("0/%X", lastLSN.Add(1)) }

// changed is n rows of posts changed by the operation.
func changed(op string, n int) []Change {
	out := inserts(n, 1)
	for i := range out {
		out[i].Op, out[i].Old = op, out[i].Row
		if op == "delete" {
			out[i].Row = nil
		}
	}
	return out
}

// hooksOf sends posts' changes to one function and its deletes to another, at a row a call.
func hooksOf(change, del string) builder {
	b := withRowsPerCall(1)
	b.hooks["posts"] = modelhooks.TableHooksView{
		modelhooks.EventAfterChange: {Function: change, RowsPerCall: 1},
		modelhooks.EventAfterDelete: {Function: del, RowsPerCall: 1},
	}
	return b
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

func startQueue(t *testing.T, m *memQueue, c caller) (*queue, context.Context) {
	t.Helper()
	q := newQueue(m, testSender(c, 8), nil)
	ctx, cancel := context.WithCancel(context.Background())
	stop := q.start(ctx)
	t.Cleanup(func() { cancel(); stop() })
	return q, ctx
}

func routed(t *testing.T, q *queue, ctx context.Context, owed []*series) []int {
	t.Helper()
	direct, err := q.route(ctx, owed)
	if err != nil {
		t.Fatal(err)
	}
	sizes := []int{}
	for _, d := range direct {
		sizes = append(sizes, d.count())
	}
	return sizes
}

func TestOnlyLargeSavesAndTheOnesBehindThemAreQueued(t *testing.T) {
	for _, c := range []struct {
		skip bool
		want string
	}{{false, "[]"}, {true, "[1]"}} {
		call := &heldCaller{hold: make(chan struct{})}
		q, ctx := startQueue(t, &memQueue{}, call)
		if got := fmt.Sprint(routed(t, q, ctx, seriesOf(t, c.skip, 1, 10))); got != "[1 10]" {
			t.Errorf("skip %v: small saves with nothing ahead go at once, got %s", c.skip, got)
		}
		if got := fmt.Sprint(routed(t, q, ctx, seriesOf(t, c.skip, 11, 1))); got != c.want {
			t.Errorf("skip %v: sent at once %s, want %s", c.skip, got, c.want)
		}
		close(call.hold)
		eventually(t, "the lane empties", func() bool { return !q.busy(posts) })
		if got := fmt.Sprint(routed(t, q, ctx, seriesOf(t, c.skip, 1))); got != "[1]" {
			t.Errorf("skip %v: once the lane is empty a small save goes at once, got %s", c.skip, got)
		}
	}
}

func TestWithoutAQueueEverySaveIsSentAtOnce(t *testing.T) {
	var q *queue
	if got := fmt.Sprint(routed(t, q, context.Background(), seriesOf(t, false, 1, 50))); got != "[1 50]" {
		t.Fatal(got)
	}
	q.start(context.Background())()
	q.passed(context.Background(), "0/1")
	if q.sending() || q.count(context.Background()).Saves != 0 {
		t.Fatal("no queue holds nothing")
	}
}

func TestASaveThatCannotBeStoredWaitsForTheOnesAheadAndIsSent(t *testing.T) {
	for _, why := range []error{errQueueFull, errors.New("disk on fire")} {
		call := &heldCaller{hold: make(chan struct{})}
		m := &memQueue{fail: map[string][]error{}}
		q, ctx := startQueue(t, m, call)
		routed(t, q, ctx, seriesOf(t, false, 11))
		m.mu.Lock()
		m.fail["put"] = []error{why}
		m.mu.Unlock()
		got := make(chan string, 1)
		go func() {
			direct, err := q.route(ctx, seriesOf(t, false, 12))
			got <- fmt.Sprint(len(direct), err)
		}()
		select {
		case g := <-got:
			t.Fatalf("%v: it did not wait, got %s", why, g)
		case <-time.After(50 * time.Millisecond):
		}
		close(call.hold)
		if g := <-got; g != "1 <nil>" {
			t.Fatalf("%v: got %s", why, g)
		}
		if n := len(call.sent()); n != 11 {
			t.Fatalf("%v: %d of the 11 calls ahead were made first", why, n)
		}
	}
}

func TestAQueueThatCannotBeReadIsLeftAloneForAWhile(t *testing.T) {
	m := &memQueue{fail: map[string][]error{"lanes": {errors.New("no such table")}}}
	m.saves = []*memSave{{queuedSave: queuedSave{lane: posts}, calls: bodies("left")}}
	call := &heldCaller{}
	q, ctx := startQueue(t, m, call)
	q.holdUntil = time.Time{}
	for range 2 {
		if got := fmt.Sprint(routed(t, q, ctx, seriesOf(t, false, 11))); got != "[11]" {
			t.Fatalf("with no queue to use the save is sent at once, got %s", got)
		}
	}
	if m.lanesRead != 1 {
		t.Fatalf("the queue was asked %d times at once", m.lanesRead)
	}
	q.askAgain = time.Time{}
	if got := fmt.Sprint(routed(t, q, ctx, nil)); got != "[]" {
		t.Fatal(got)
	}
	eventually(t, "what an earlier session left is sent", func() bool { return strings.Join(call.sent(), ",") == "left" })
}

func TestADrainSurvivesFailuresAndMakesEachCallOnce(t *testing.T) {
	oops := errors.New("oops")
	m := &memQueue{fail: map[string][]error{"next": {oops}, "done": {oops, oops}}}
	m.saves = []*memSave{{queuedSave: queuedSave{lane: posts}, calls: bodies("a", "damaged", "b")}}
	call := &heldCaller{}
	q, ctx := startQueue(t, m, call)
	routed(t, q, ctx, nil)
	eventually(t, "the lane empties", func() bool { return !q.busy(posts) })
	if got := strings.Join(call.sent(), ","); got != "a,b" {
		t.Fatalf("calls made: %s", got)
	}
}

func TestAStopLeavesTheCallInFlightForNextTime(t *testing.T) {
	m := &memQueue{saves: []*memSave{{queuedSave: queuedSave{lane: posts}, calls: bodies("a", "b")}}}
	call := &heldCaller{hold: make(chan struct{})}
	q := newQueue(m, testSender(call, 8), nil)
	ctx, cancel := context.WithCancel(context.Background())
	stop := q.start(ctx)
	routed(t, q, ctx, nil)
	eventually(t, "the first call", func() bool { return len(call.sent()) == 1 })
	cancel()
	stop()
	if m.saves[0].next != 0 || q.sending() {
		t.Fatalf("next %d, sending %v", m.saves[0].next, q.sending())
	}
	if _, err := q.route(ctx, seriesOf(t, false, 11)); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestAFunctionThatIsDownGivesUpTheRestOfAQueuedSave(t *testing.T) {
	m := &memQueue{saves: []*memSave{{queuedSave: queuedSave{lane: posts}, calls: bodies("a", "b", "c", "d", "e")}}}
	call := &heldCaller{down: true}
	letters := &memStore{}
	q, ctx := startQueue(t, m, call)
	q.sender.dead = letters
	q.hooks = func() map[string]modelhooks.TableHooksView {
		return map[string]modelhooks.TableHooksView{"posts": {modelhooks.EventAfterChange: {TimeoutMs: 1234}}}
	}
	routed(t, q, ctx, nil)
	eventually(t, "the lane empties", func() bool { return !q.busy(posts) })
	if n := len(call.sent()); n != giveUpAfter*q.sender.attempts {
		t.Fatalf("%d calls, want the first %d tried and the rest not", n, giveUpAfter)
	}
	if call.limits[0] != 1234 {
		t.Fatalf("a queued call should get the timeout the hook has now, got %d", call.limits[0])
	}
	if kept, _ := letters.List(ctx, ListFilter{Limit: 50}); len(kept) != 5 {
		t.Fatalf("%d dead letters, want 5", len(kept))
	}
}

func TestTheQueueIsCountedNowAndThenAndClearedHourly(t *testing.T) {
	m := &memQueue{fail: map[string][]error{"prune": {errors.New("oops"), errors.New("oops")}, "backlog": {errors.New("oops")}}}
	m.saves = []*memSave{{queuedSave: queuedSave{lane: posts}, calls: bodies("a")}}
	q, ctx := startQueue(t, m, &heldCaller{hold: make(chan struct{})})
	routed(t, q, ctx, nil)
	if got := q.count(ctx); got.Saves != 0 {
		t.Fatalf("a count that failed says %+v", got)
	}
	q.counted = time.Time{}
	if got := q.count(ctx); got.Saves != 1 || got.Calls != 1 {
		t.Fatalf("counted %+v", got)
	}
	q.passed(ctx, "0/1")
	q.passed(ctx, "0/2")
	if len(m.fail["prune"]) != 1 {
		t.Fatal("finished saves should be cleared once an hour")
	}
}

func TestACallThatCannotBeReadOrPackedStopsTheStore(t *testing.T) {
	r := &chunkRows{calls: unreadable{}, room: 1 << 20}
	if r.Next() || r.Err() == nil || r.Next() {
		t.Fatalf("want an error and no rows, got %v", r.Err())
	}
}

// What commits before a large save goes out before it, and not while it is being sent.
func TestWhatIsAheadOfALargeSaveIsSentBeforeItIsStored(t *testing.T) {
	m, call := &memQueue{}, &heldCaller{}
	q, ctx := startQueue(t, m, call)
	owed := seriesOf(t, false, 1, 11)
	if left := routed(t, q, ctx, owed); len(left) != 0 {
		t.Fatalf("left to send: %v", left)
	}
	eventually(t, "the lane empties", func() bool { return !q.busy(posts) })
	first, _ := owed[0].delivery(0)
	if sent := call.sent(); len(sent) != 12 || sent[0] != string(first.Body) {
		t.Fatalf("%d calls, starting %s", len(sent), sent[0])
	}
}

func TestABatchReadAgainRepeatsNothingThatIsDealtWith(t *testing.T) {
	m, call := &memQueue{}, &heldCaller{}
	q, ctx := startQueue(t, m, call)
	owed := seriesOf(t, false, 1, 11, 1)
	left := routed(t, q, ctx, owed)
	eventually(t, "the lane empties", func() bool { return !q.busy(posts) })
	made := len(call.sent())
	if made+len(left) != 13 {
		t.Fatalf("%d calls made and %d left, want 13", made, len(left))
	}
	again := routed(t, q, ctx, owed[:2])
	eventually(t, "the lane empties", func() bool { return !q.busy(posts) })
	if len(again) != 0 || len(call.sent()) != made {
		t.Fatalf("%v sent again, and %d more from the queue", again, len(call.sent())-made)
	}
}

func TestACommitWithNoAnswerIsReadAgainRatherThanSentTwice(t *testing.T) {
	m := &memQueue{fail: map[string][]error{"commit": {fmt.Errorf("%w: gone", errUnsure)}}}
	call := &heldCaller{}
	q, ctx := startQueue(t, m, call)
	owed := seriesOf(t, false, 11)
	if _, err := q.route(ctx, owed); !errors.Is(err, errUnsure) {
		t.Fatalf("want the batch read again, got %v", err)
	}
	if left := routed(t, q, ctx, owed); len(left) != 0 {
		t.Fatalf("left to send: %v", left)
	}
	eventually(t, "the lane empties", func() bool { return !q.busy(posts) })
	if n := len(call.sent()); n != 11 {
		t.Fatalf("%d calls, want 11", n)
	}
}

func TestACallMadeButNotRecordedIsNotMadeAgain(t *testing.T) {
	m := &memQueue{fail: map[string][]error{"done": {errors.New("a"), errors.New("b")}}}
	m.saves = []*memSave{{queuedSave: queuedSave{lane: posts}, calls: bodies("a", "b")}}
	call := &heldCaller{}
	q, ctx := startQueue(t, m, call)
	q.patience = 0
	routed(t, q, ctx, nil)
	eventually(t, "the lane is given up on", func() bool { return !q.sending() })
	if q.ready(ctx) {
		t.Fatal("a lane given up on should put the queue aside")
	}
	q.askAgain, q.patience = time.Time{}, time.Minute
	if !q.ready(ctx) {
		t.Fatal("the queue should be asked again")
	}
	eventually(t, "the lane empties", func() bool { return !q.sending() })
	if got := strings.Join(call.sent(), ","); got != "a,b" {
		t.Fatalf("calls made: %s", got)
	}
}

func TestACallThatCannotBeKeptStaysInTheQueue(t *testing.T) {
	m := &memQueue{saves: []*memSave{{queuedSave: queuedSave{lane: posts}, calls: bodies("a")}}}
	q, ctx := startQueue(t, m, &heldCaller{down: true})
	q.patience = 0
	for why, next := range map[error]int{
		errors.New("no room"): 0,
		&pgconn.PgError{Code: "22P05", Message: "unsupported Unicode escape sequence"}: 1,
	} {
		m.saves[0].next = 0
		q.sender.dead = &memStore{saveErr: why}
		if _, err := q.turn(ctx, posts, new(int)); (err == nil) != (next == 1) || m.saves[0].next != next {
			t.Errorf("%v: next %d, %v", why, m.saves[0].next, err)
		}
	}
}

func TestTheReaderWaitsForAQueueItCannotReadYet(t *testing.T) {
	m := &memQueue{fail: map[string][]error{"lanes": {errors.New("starting up"), fmt.Errorf("%w: no table", errNoQueue)}}}
	q, ctx := startQueue(t, m, &heldCaller{})
	if q.ready(ctx) || !q.holding() {
		t.Fatal("what an earlier session left may not be overtaken")
	}
	q.askAgain = time.Time{}
	if q.ready(ctx) || q.holding() {
		t.Fatal("there is nothing to wait for where there is no queue")
	}
}

func TestASmallSaveWaitsForRoomBehindALargeOne(t *testing.T) {
	m, call := &memQueue{fail: map[string][]error{}}, &heldCaller{hold: make(chan struct{})}
	q, ctx := startQueue(t, m, call)
	routed(t, q, ctx, seriesOf(t, false, 11))
	m.mu.Lock()
	m.fail["put"] = []error{errQueueFull}
	m.mu.Unlock()
	if left := routed(t, q, ctx, seriesOf(t, false, 1)); len(left) != 0 || len(m.saves) != 2 {
		t.Fatalf("%v left to send, %d stored", left, len(m.saves))
	}
	close(call.hold)
}

func TestAHookThatMovedIsSentWhereItIsNow(t *testing.T) {
	d := Delivery{Table: "posts", Event: modelhooks.EventAfterChange, Function: "old"}
	moved := map[string]modelhooks.TableHooksView{"posts": {modelhooks.EventAfterChange: {Function: "new"}}}
	if got := asConfigured(moved, d).Function; got != "new" {
		t.Errorf("sent to %s", got)
	}
	if got := asConfigured(nil, d).Function; got != "old" {
		t.Errorf("with no manifest to go by, sent to %s", got)
	}
}

func TestAWaitOnTheQueueEndsWithTheSession(t *testing.T) {
	m := &memQueue{fail: map[string][]error{}}
	q, _ := startQueue(t, m, &heldCaller{hold: make(chan struct{})})
	routed(t, q, q.ctx, seriesOf(t, false, 11))
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := q.waitIdle(ended, seriesOf(t, false, 1)[0]); !errors.Is(err, context.Canceled) {
		t.Errorf("waiting: %v", err)
	}
	m.mu.Lock()
	m.fail["put"] = []error{errors.New("cut off")}
	m.mu.Unlock()
	if _, err := q.put(ended, seriesOf(t, false, 11)[0]); !errors.Is(err, context.Canceled) {
		t.Errorf("storing: %v", err)
	}
}

func TestAPackedCallThatIsNotWhatWasPackedIsAnError(t *testing.T) {
	zip := func(s string) []byte {
		var out bytes.Buffer
		gz := gzip.NewWriter(&out)
		_, _ = gz.Write([]byte(s))
		_ = gz.Close()
		return out.Bytes()
	}
	whole := zip("{}\n" + strings.Repeat("body", 2000))
	for what, stored := range map[string][]byte{
		"nothing": nil, "no head": zip("{}"), "a head that is not JSON": zip("?\nbody"), "cut short": whole[:len(whole)-9],
	} {
		if err := unpack(stored, &Delivery{}); err == nil {
			t.Errorf("%s: no error", what)
		}
	}
}

// Functions that do not answer hold a slot for their whole timeout, so they share slots of their own.
func TestHooksThatDoNotAnswerLeaveTheSlotsToTheOthers(t *testing.T) {
	m := &memQueue{saves: []*memSave{{queuedSave: queuedSave{lane: posts}, calls: bodies("a")}}}
	call := &heldCaller{}
	q, ctx := startQueue(t, m, call)
	for range queueWorkers {
		q.slow <- struct{}{}
	}
	missed := 1
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := q.turn(short, posts, &missed); !errors.Is(err, context.DeadlineExceeded) || len(call.sent()) != 0 {
		t.Fatalf("a hook that is not answering took a slot kept for the others: %v, %v", err, call.sent())
	}
	missed = 0
	if more, err := q.turn(ctx, posts, &missed); !more || err != nil || len(call.sent()) != 1 {
		t.Fatalf("a hook that answers waited behind ones that do not: %v, %v", more, err)
	}
}

// A database restored to an earlier moment counts its change log from there again, so what was stored
// before says nothing about the saves that follow.
func TestARestoredDatabaseForgetsWhatWasStored(t *testing.T) {
	m := &memQueue{}
	q, ctx := startQueue(t, m, &heldCaller{})
	early := seriesOf(t, false, 1)
	routed(t, q, ctx, seriesOf(t, false, 11))
	eventually(t, "the lane empties", func() bool { return !q.busy(posts) })
	m.mu.Lock()
	m.saves = nil
	m.mu.Unlock()
	q.loaded = false
	if left := routed(t, q, ctx, early); len(left) != 1 {
		t.Fatal("a save of the restored database was skipped")
	}
}

func TestATransactionReadAgainRepeatsNoneOfItsSaves(t *testing.T) {
	call := &heldCaller{}
	q, ctx := startQueue(t, &memQueue{}, call)
	owed := seriesFrom(t, withRowsPerCall(1), stubTxn{lsn: nextLSN(), changes: append(changed("insert", 1), changed("update", 11)...)})
	for range 2 {
		if left := routed(t, q, ctx, owed); len(left) != 0 {
			t.Fatalf("left to send: %v", left)
		}
		eventually(t, "the lane empties", func() bool { return !q.busy(posts) })
	}
	if n := len(call.sent()); n != 12 {
		t.Fatalf("%d calls, want each of the 12 once", n)
	}
}

// The function a save is for can change between two reads, so a save is not to be taken for dealt with
// because one of another function was stored after it.
func TestASaveForAnotherFunctionOfTheTableGoesFirstToo(t *testing.T) {
	call := &heldCaller{}
	q, ctx := startQueue(t, &memQueue{}, call)
	txns := []stubTxn{{lsn: nextLSN(), changes: changed("update", 1)}, {lsn: nextLSN(), changes: changed("delete", 11)}}
	if left := routed(t, q, ctx, seriesFrom(t, hooksOf("on-change", "on-delete"), txns...)); len(left) != 0 {
		t.Fatalf("the change is still to be sent with the delete stored: %v", left)
	}
	eventually(t, "the lane empties", func() bool { return !q.sending() })
	left := routed(t, q, ctx, seriesFrom(t, hooksOf("on-delete", "moved"), txns...))
	eventually(t, "the lanes empty", func() bool { return !q.sending() })
	if len(left) != 0 || len(call.sent()) != 12 {
		t.Fatalf("read again with the hooks moved: %v to send, %d calls made", left, len(call.sent()))
	}
}

// Taking a hook away from another table moves that table's changes out of the batch. It must not make a
// save that was never sent look like one that was.
func TestASavesPlaceIsAmongThoseOfItsOwnTable(t *testing.T) {
	notes := changed("insert", 1)
	notes[0].Table = "notes"
	own := append(changed("insert", 1), changed("update", 1)...)
	with := seriesFrom(t, withRowsPerCall(1), stubTxn{lsn: "0/9", changes: append(notes, own...)})
	without := seriesFrom(t, withRowsPerCall(1), stubTxn{lsn: "0/9", changes: own})
	for i := range 2 {
		if a, b := with[i].place(), without[i].place(); a != b || a.kind != i {
			t.Errorf("save %d is at %+v with the other table and %+v without", i, a, b)
		}
	}
}

func TestASaveWaitsBehindOneMovedToItsFunction(t *testing.T) {
	m, call := &memQueue{}, &heldCaller{hold: make(chan struct{})}
	q, ctx := startQueue(t, m, call)
	var hooks atomic.Pointer[builder]
	q.hooks = func() map[string]modelhooks.TableHooksView { return hooks.Load().hooks }
	before := hooksOf("old", "on-delete")
	hooks.Store(&before)
	large := seriesFrom(t, before, stubTxn{lsn: nextLSN(), changes: changed("update", 11)})
	routed(t, q, ctx, large)
	moved := hooksOf("new", "on-delete")
	hooks.Store(&moved)
	later := seriesFrom(t, moved, stubTxn{lsn: nextLSN(), changes: changed("update", 1)})
	if left := routed(t, q, ctx, later); len(left) != 0 {
		t.Fatal("it went to the function ahead of what was moved there")
	}
	if got := m.saves[1].lane.function; got != "old" {
		t.Fatalf("it is in the lane of %q, which is sent beside the one it should follow", got)
	}
	close(call.hold)
	eventually(t, "everything is sent", func() bool { return !q.sending() })
}

func TestAWaitEndsWhenTheQueueWorksAgain(t *testing.T) {
	m, call := &memQueue{fail: map[string][]error{}}, &heldCaller{hold: make(chan struct{})}
	q, ctx := startQueue(t, m, call)
	defer close(call.hold)
	routed(t, q, ctx, seriesOf(t, false, 11))
	q.loaded, q.askAgain, q.holdUntil = false, time.Now().Add(50*time.Millisecond), time.Time{}
	short, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if left := routed(t, q, short, seriesOf(t, false, 1)); len(left) != 0 || len(m.saves) != 2 {
		t.Fatalf("%v left to send, %d stored", left, len(m.saves))
	}
}

// A save behind one of another function is still for its own, whatever the hooks are by the time it goes.
func TestACallKeepsItsOwnFunctionInAnotherLane(t *testing.T) {
	var p packer
	stored, err := p.pack(Delivery{DeliveryID: "a", Function: "on-delete", Body: []byte("{}")})
	if err != nil {
		t.Fatal(err)
	}
	c := Delivery{Table: "posts", Event: modelhooks.EventAfterDelete, Function: "on-change"}
	if err := unpack(stored, &c); err != nil {
		t.Fatal(err)
	}
	if got := asConfigured(hooksOf("on-change", "on-delete").hooks, c).Function; got != "on-delete" {
		t.Fatalf("sent to %s", got)
	}
}
