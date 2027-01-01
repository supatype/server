package changelog

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Large saves against a real Postgres, named as for the other live tests. The memory the server needs
// for them is what made these tests: run the compiled test in a container with a 64 MB limit to see it.

// largeCall is one call of a large save, without its rows.
type largeCall struct {
	DeliveryID  string
	Part        struct{ Number, Total int }
	Rows        int
	First, Last string
	Ordered     bool
}

// largeWorker keeps a line about each call and throws its rows away.
type largeWorker struct {
	mu    sync.Mutex
	calls []largeCall
	srv   *httptest.Server
	// before, when set, runs before a call is answered, with how many calls came before it.
	before func(n int)
}

func newLargeWorker(t *testing.T) *largeWorker {
	w := &largeWorker{}
	w.srv = httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(w.srv.Close)
	return w
}

func (w *largeWorker) serve(rw http.ResponseWriter, req *http.Request) {
	var p struct {
		DeliveryID string
		Part       struct{ Number, Total int }
		Rows       []struct{ ID json.Number }
	}
	raw, _ := io.ReadAll(req.Body)
	if err := json.Unmarshal(raw, &p); err != nil || len(p.Rows) == 0 {
		rw.WriteHeader(http.StatusInternalServerError)
		return
	}
	call := largeCall{DeliveryID: p.DeliveryID, Part: p.Part, Rows: len(p.Rows), Ordered: true}
	call.First, call.Last = p.Rows[0].ID.String(), p.Rows[len(p.Rows)-1].ID.String()
	first, _ := p.Rows[0].ID.Int64()
	for i, r := range p.Rows {
		if n, _ := r.ID.Int64(); n != first+int64(i) {
			call.Ordered = false
		}
	}
	w.mu.Lock()
	n := len(w.calls)
	w.calls = append(w.calls, call)
	w.mu.Unlock()
	if w.before != nil {
		w.before(n)
	}
	rw.WriteHeader(http.StatusNoContent)
}

func (w *largeWorker) snapshot() []largeCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]largeCall(nil), w.calls...)
}

func (w *largeWorker) waitRows(t *testing.T, rows int) []largeCall {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		total := 0
		for _, c := range w.snapshot() {
			total += c.Rows
		}
		if total >= rows {
			time.Sleep(time.Second)
			return w.snapshot()
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("only %d calls came", len(w.snapshot()))
	return nil
}

func largeSetup(t *testing.T, w *largeWorker) Config {
	t.Helper()
	cfg := liveSetup(t, newStubWorker(t))
	cfg.Resolve = func(fn string) (string, error) { return w.srv.URL + "/" + fn, nil }
	return cfg
}

// saveRows inserts ids 1 to n in one statement, each row about 500 bytes.
func saveRows(t *testing.T, dsn string, n int) {
	t.Helper()
	exec(t, dsn, fmt.Sprintf(`INSERT INTO public.live_posts SELECT i, repeat('x', 400), 'hidden' FROM generate_series(1, %d) i`, n))
}

func TestLiveALargeSaveArrivesInOrderInCallsOfOneHundred(t *testing.T) {
	const rows = 16_000
	w := newLargeWorker(t)
	cfg := largeSetup(t, w)
	_, stop := start(t, cfg)
	defer stop()
	saveRows(t, cfg.DSN, rows)

	calls := w.waitRows(t, rows)
	if len(calls) != rows/100 {
		t.Fatalf("%d rows came in %d calls, want %d", rows, len(calls), rows/100)
	}
	for i, c := range calls {
		first := i*100 + 1
		if c.Rows != 100 || !c.Ordered || c.First != fmt.Sprint(first) || c.Last != fmt.Sprint(first+99) {
			t.Fatalf("call %d: %+v", i+1, c)
		}
		if c.Part.Number != i+1 || c.Part.Total != rows/100 || !strings.HasSuffix(c.DeliveryID, fmt.Sprintf(":insert:%d-%d", first, first+99)) {
			t.Fatalf("call %d: %+v", i+1, c)
		}
	}
}

func TestLiveALargeSaveCutShortStartsAgainWithTheSameIDs(t *testing.T) {
	const rows = 1_000
	w := newLargeWorker(t)
	cfg := largeSetup(t, w)
	reached := make(chan struct{})
	hold := make(chan struct{})
	w.before = func(n int) {
		if n == 3 {
			close(reached)
			<-hold
		}
	}
	_, stop := start(t, cfg)
	saveRows(t, cfg.DSN, rows)
	<-reached
	go func() { time.Sleep(200 * time.Millisecond); close(hold) }()
	stop()
	sent := len(w.snapshot())
	if sent != 4 {
		t.Fatalf("%d calls before the stop, want 4", sent)
	}

	_, stop = start(t, cfg)
	defer stop()
	calls := w.waitRows(t, rows+sent*100)
	if len(calls) != sent+rows/100 {
		t.Fatalf("%d calls in all, want the %d cut short and then all %d", len(calls), sent, rows/100)
	}
	for i := range sent {
		if calls[i].DeliveryID != calls[sent+i].DeliveryID {
			t.Fatalf("call %d was %q and came again as %q", i+1, calls[i].DeliveryID, calls[sent+i].DeliveryID)
		}
	}
}

// The reader lock goes with the session, so a delivery that carried on without it could run beside
// another replica's.
func TestLiveALostSessionStopsTheDelivery(t *testing.T) {
	const rows = 500
	w := newLargeWorker(t)
	cfg := largeSetup(t, w)
	l := New(cfg)
	l.sessionCheck = 50 * time.Millisecond
	var once sync.Once
	w.before = func(n int) {
		if n != 1 {
			return
		}
		once.Do(func() {
			exec(t, cfg.DSN, fmt.Sprintf(`SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND classid = %d AND objid = %d`, readerLockClass, readerLockID))
			time.Sleep(time.Second)
		})
	}
	stop := run(l)
	defer stop()
	waitReader(t, l)
	saveRows(t, cfg.DSN, rows)

	calls := w.waitRows(t, rows+200)
	if len(calls) != 2+rows/100 {
		t.Fatalf("%d calls, want the two before the session went and then all %d", len(calls), rows/100)
	}
	if calls[2].DeliveryID != calls[0].DeliveryID {
		t.Fatalf("the save should start again, got %q", calls[2].DeliveryID)
	}
}
