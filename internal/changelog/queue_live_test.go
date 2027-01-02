package changelog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/supatype/server/internal/modelhooks"
)

// The queue of large saves against a real Postgres, named as for the other live tests. The tables are
// made by the migration that ships.

const queueMigration = "../../migrations/20270101200000_add_hook_saves.up.sql"

func liveQueue(t *testing.T) *PGQueue {
	t.Helper()
	dsn := liveDSN(t)
	raw, err := os.ReadFile(queueMigration)
	if err != nil {
		t.Fatal(err)
	}
	drop := `drop table if exists auth.hook_save_parts, auth.hook_saves`
	exec(t, dsn, `create schema if not exists auth`, drop, strings.ReplaceAll(string(raw), `{{ index .Options "Namespace" }}`, "auth"))
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close(); exec(t, dsn, drop) })
	return NewPGQueue(pool)
}

// queueCall is one call a hook got, by where its rows start.
type queueCall struct {
	Table, DeliveryID, Title string
	Part, Total              int
}

// queueWorker records calls and can hold one until it is let go.
type queueWorker struct {
	mu    sync.Mutex
	calls []queueCall
	hold  func(c queueCall, n int)
	srv   *httptest.Server
}

func (w *queueWorker) serve(rw http.ResponseWriter, req *http.Request) {
	var p struct {
		Table, DeliveryID string
		Part              struct{ Number, Total int }
		Rows              []struct{ Title string }
	}
	raw, _ := io.ReadAll(req.Body)
	if err := json.Unmarshal(raw, &p); err != nil || len(p.Rows) == 0 {
		rw.WriteHeader(http.StatusInternalServerError)
		return
	}
	c := queueCall{Table: p.Table, DeliveryID: p.DeliveryID, Title: p.Rows[0].Title, Part: p.Part.Number, Total: p.Part.Total}
	w.mu.Lock()
	n := len(w.calls)
	w.calls = append(w.calls, c)
	w.mu.Unlock()
	if w.hold != nil {
		w.hold(c, n)
	}
	rw.WriteHeader(http.StatusNoContent)
}

func (w *queueWorker) snapshot() []queueCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]queueCall(nil), w.calls...)
}

func (w *queueWorker) waitFor(t *testing.T, what string, found func([]queueCall) bool) []queueCall {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if calls := w.snapshot(); found(calls) {
			return calls
		}
	}
	t.Fatalf("%s never came; %d calls did: %+v", what, len(w.snapshot()), w.snapshot())
	return nil
}

// queueSetup hooks live_posts and live_notes, both with the queue.
func queueSetup(t *testing.T, skip bool) (*queueWorker, Config) {
	t.Helper()
	w := &queueWorker{}
	w.srv = httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(w.srv.Close)
	cfg := liveSetup(t, newStubWorker(t))
	exec(t, cfg.DSN, `DROP TABLE IF EXISTS public.live_notes`, `CREATE TABLE public.live_notes (id int PRIMARY KEY, title text)`)
	hook := modelhooks.TableHooksView{modelhooks.EventAfterChange: {Function: "on-change", TimeoutMs: 20000, SkipLargeSaves: skip}}
	cfg.Hooks = func() map[string]modelhooks.TableHooksView {
		return map[string]modelhooks.TableHooksView{"live_posts": hook, "live_notes": hook}
	}
	cfg.Shapes = func() modelhooks.ShapeFunc {
		return func(string) (modelhooks.TableShape, bool) {
			return modelhooks.TableShape{PrimaryKey: []string{"id"}}, true
		}
	}
	cfg.Resolve = func(fn string) (string, error) { return w.srv.URL + "/" + fn, nil }
	cfg.Queue = liveQueue(t)
	return w, cfg
}

// holdFirst holds the worker's first call until release, and says when it has come.
func holdFirst(w *queueWorker) (reached chan struct{}, release func()) {
	reached, held := make(chan struct{}), make(chan struct{})
	w.hold = func(_ queueCall, n int) {
		if n == 0 {
			close(reached)
			<-held
		}
	}
	return reached, sync.OnceFunc(func() { close(held) })
}

func came(t *testing.T, reached chan struct{}) {
	t.Helper()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the call to hold never came")
	}
}

func importPosts(t *testing.T, dsn string, rows int) {
	t.Helper()
	exec(t, dsn, fmt.Sprintf(`INSERT INTO public.live_posts SELECT i, 'import', 'x' FROM generate_series(1, %d) i`, rows))
}

func titled(title string) func([]queueCall) bool {
	return func(calls []queueCall) bool {
		for _, c := range calls {
			if c.Title == title {
				return true
			}
		}
		return false
	}
}

func atLeast(n int) func([]queueCall) bool {
	return func(calls []queueCall) bool { return len(calls) >= n }
}

func TestLiveALargeSaveDoesNotHoldOtherTablesBack(t *testing.T) {
	w, cfg := queueSetup(t, false)
	reached, release := holdFirst(w)
	l, stop := start(t, cfg)
	defer stop()
	defer release()
	importPosts(t, cfg.DSN, 1500)
	came(t, reached)
	exec(t, cfg.DSN, `INSERT INTO public.live_notes VALUES (1, 'note')`)
	w.waitFor(t, "the note", titled("note"))
	for end := time.Now().Add(5 * time.Second); l.Status().QueuedSaves != 1 && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
	}
	if st := l.Status(); st.QueuedSaves != 1 || st.QueuedCalls != 15 || st.OldestQueuedAt == nil {
		t.Fatalf("status %+v", st)
	}
	release()
	calls := w.waitFor(t, "the whole import", atLeast(16))
	part := 0
	for _, c := range calls {
		if c.Title == "import" {
			part++
			if c.Part != part || c.Total != 15 {
				t.Fatalf("call %+v came where part %d belongs", c, part)
			}
		}
	}
}

func TestLiveALaterSaveOfTheSameTableWaitsUnlessToldNotTo(t *testing.T) {
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprintf("skip %v", skip), func(t *testing.T) {
			w, cfg := queueSetup(t, skip)
			reached, release := holdFirst(w)
			_, stop := start(t, cfg)
			defer stop()
			defer release()
			importPosts(t, cfg.DSN, 1500)
			came(t, reached)
			exec(t, cfg.DSN, `UPDATE public.live_posts SET title = 'edit' WHERE id = 1500`, `INSERT INTO public.live_notes VALUES (1, 'note')`)
			w.waitFor(t, "the note", titled("note"))
			if early := titled("edit")(w.snapshot()); early && !skip {
				t.Fatal("the edit went ahead of the import")
			}
			if skip {
				w.waitFor(t, "the edit, ahead of the import", titled("edit"))
				return
			}
			release()
			calls := w.waitFor(t, "the edit", titled("edit"))
			if last := calls[len(calls)-1]; last.Title != "edit" || len(calls) != 17 {
				t.Fatalf("the edit should come last of 17, got %d ending %+v", len(calls), last)
			}
		})
	}
}

func TestLiveARestartCarriesOnFromTheNextPart(t *testing.T) {
	w, cfg := queueSetup(t, false)
	reached, held := make(chan struct{}), make(chan struct{})
	w.hold = func(_ queueCall, n int) {
		if n == 4 {
			close(reached)
			<-held
		}
	}
	_, stop := start(t, cfg)
	importPosts(t, cfg.DSN, 2000)
	came(t, reached)
	stop()
	close(held)

	_, stop = start(t, cfg)
	defer stop()
	w.waitFor(t, "the rest", atLeast(21))
	time.Sleep(500 * time.Millisecond)
	calls := w.snapshot()
	if len(calls) != 21 {
		t.Fatalf("%d calls, want 20 and the one in flight again", len(calls))
	}
	if calls[5].DeliveryID != calls[4].DeliveryID || calls[20].Part != 20 {
		t.Fatalf("want part 5 twice and then on to 20, got %+v", calls[3:])
	}
}

// liveSave is a stored save of n one-row calls.
func liveSave(key string, n int) (queuedSave, deliveryRun) {
	save := queuedSave{
		lane: lane{"public", "posts", "index-post"}, key: key, commitLSN: "0/10", operation: "insert",
		event: modelhooks.EventAfterChange, depth: 2, view: modelhooks.HookConfigView{TimeoutMs: 700, OnUnavailable: "log"},
	}
	run := make(deliveryRun, n)
	for i := range run {
		run[i] = Delivery{DeliveryID: fmt.Sprintf("%s:%d", key, i), Body: fmt.Appendf(nil, `{"n":%d}`, i), RowKeys: json.RawMessage(`[{"id":1}]`)}
	}
	return save, run
}

func TestLiveASaveIsStoredOnceAndGivenBackInOrder(t *testing.T) {
	q, ctx := liveQueue(t), context.Background()
	save, run := liveSave("0/10:a", 2)
	for range 2 {
		if err := q.Put(ctx, save, run); err != nil {
			t.Fatal(err)
		}
	}
	if b, err := q.Backlog(ctx); err != nil || b.Saves != 1 || b.Calls != 2 || b.Oldest.IsZero() {
		t.Fatalf("backlog %+v, %v", b, err)
	}
	if lanes, err := q.Lanes(ctx); err != nil || len(lanes) != 1 || lanes[0] != (laneState{save.lane, true, place{0x10, 0}}) {
		t.Fatalf("lanes %+v, %v", lanes, err)
	}
	for i := range run {
		c := nextCall(t, q, save.lane)
		if c.unreadable != nil {
			t.Fatalf("call %d: %+v", i, c)
		}
		want := Delivery{
			Event: save.event, Function: save.function, View: save.view, Depth: 2, Schema: "public", Table: "posts", Operation: "insert",
			DeliveryID: run[i].DeliveryID, Body: run[i].Body, RowKeys: run[i].RowKeys,
		}
		if fmt.Sprintf("%+v", c.Delivery) != fmt.Sprintf("%+v", want) || c.missed != i {
			t.Fatalf("call %d came back as %+v, want %+v", i, c, want)
		}
		if err := q.Done(ctx, c, i+1); err != nil {
			t.Fatal(err)
		}
	}
	// A change log read again after a crash offers the same save again.
	if err := q.Put(ctx, save, run); err != nil {
		t.Fatal(err)
	}
	if c, err := q.Next(ctx, save.lane); err != nil || len(c) != 0 {
		t.Fatalf("a finished save was queued again: %+v, %v", c, err)
	}
	if lanes, err := q.Lanes(ctx); err != nil || len(lanes) != 1 || lanes[0] != (laneState{save.lane, false, place{0x10, 0}}) {
		t.Fatalf("a finished save should still say how far its lane has come: %+v, %v", lanes, err)
	}
}

// nextCall is the one call the lane may make now.
func nextCall(t *testing.T, q *PGQueue, l lane) *queuedCall {
	t.Helper()
	calls, err := q.Next(context.Background(), l)
	if err != nil || len(calls) != 1 {
		t.Fatalf("%d calls, want 1: %v", len(calls), err)
	}
	return calls[0]
}

func TestLiveSmallSavesGoSideBySideOnceTheLargeOneAheadIsSent(t *testing.T) {
	q, ctx := liveQueue(t), context.Background()
	sizes := []int{11, 1, 2, 1, 11, 1}
	for i, n := range sizes {
		save, run := liveSave(fmt.Sprintf("0/%d0:a", i+1), n)
		if err := q.Put(ctx, save, run); err != nil {
			t.Fatal(err)
		}
	}
	var turns []int
	for {
		calls, err := q.Next(ctx, posts)
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) == 0 {
			break
		}
		turns = append(turns, len(calls))
		for _, c := range calls {
			if err := q.Done(ctx, c, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := fmt.Sprint(turns); got != "[1 1 1 1 1 1 1 1 1 1 1 3 1 1 1 1 1 1 1 1 1 1 1 1 1]" {
		t.Fatalf("calls in each turn: %s", got)
	}
}

func TestLiveACopyOfTheDatabaseLeavesTheOriginalsSavesAlone(t *testing.T) {
	q, ctx, dsn := liveQueue(t), context.Background(), liveDSN(t)
	save, run := liveSave("0/10:a", 1)
	if err := q.Put(ctx, save, run); err != nil {
		t.Fatal(err)
	}
	exec(t, dsn, `update auth.hook_saves set cluster = cluster - 1 where id > 0`)
	lanes, err := q.Lanes(ctx)
	calls, nextErr := q.Next(ctx, save.lane)
	backlog, countErr := q.Backlog(ctx)
	if err := errors.Join(err, nextErr, countErr); err != nil || len(lanes)+len(calls)+int(backlog.Saves) != 0 {
		t.Fatalf("lanes %v, calls %v, backlog %+v, %v", lanes, calls, backlog, err)
	}
}

func TestLiveADatabaseThatTakesNoWritesHasNoQueue(t *testing.T) {
	q, dsn := liveQueue(t), liveDSN(t)
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pc.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(context.Background(), pc)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := NewPGQueue(pool).Lanes(context.Background()); !errors.Is(err, errNoQueue) {
		t.Fatalf("read only: %v", err)
	}
	exec(t, dsn, `drop table auth.hook_save_parts, auth.hook_saves`)
	if _, err := q.Lanes(context.Background()); !errors.Is(err, errNoQueue) {
		t.Fatalf("no tables: %v", err)
	}
}

// A change log read again from further back, as after a crash of Postgres, offers saves that were sent
// before the import. Sent again behind it, they would leave the hook with their older values.
func TestLiveASaveFromBeforeTheImportIsNotSentAfterIt(t *testing.T) {
	w, cfg := queueSetup(t, false)
	ctx := context.Background()
	s := slot{conn: connect(t, cfg.DSN), name: cfg.Slot}
	if err := s.ensure(ctx); err != nil {
		t.Fatal(err)
	}
	exec(t, cfg.DSN, `INSERT INTO public.live_posts VALUES (5000, 'before', 'x')`)
	importPosts(t, cfg.DSN, 1500)
	// A session that ends after the batch is dealt with and before the slot moves.
	l := New(cfg)
	stop := l.queue.start(ctx)
	read, err := peekBatch(ctx, s, func(_, table string) bool { return table == "live_posts" })
	if err != nil {
		t.Fatal(err)
	}
	defer read.close()
	calls := newSpool()
	defer calls.close()
	owed, err := l.builder().series(ctx, read, nil, calls)
	if err != nil {
		t.Fatal(err)
	}
	direct, err := l.queue.route(ctx, owed)
	if err != nil || len(direct) != 0 {
		t.Fatalf("%d left to send, %v", len(direct), err)
	}
	w.waitFor(t, "the import", atLeast(3))
	stop()
	_ = s.conn.Close(ctx)

	_, stopAgain := start(t, cfg)
	defer stopAgain()
	w.waitFor(t, "the rest", func(c []queueCall) bool { return c[len(c)-1].Part == 15 })
	time.Sleep(500 * time.Millisecond)
	got := w.snapshot()
	if got[0].Title != "before" {
		t.Fatalf("the save before the import should go first, got %+v", got[0])
	}
	for _, c := range got[1:] {
		if c.Title == "before" {
			t.Fatal("the save from before the import came again after it")
		}
	}
}

func TestLiveFinishedSavesAreForgottenOnceTheChangeLogIsPast(t *testing.T) {
	q, ctx, dsn := liveQueue(t), context.Background(), liveDSN(t)
	save, run := liveSave("0/10:a", 1)
	if err := q.Put(ctx, save, run); err != nil {
		t.Fatal(err)
	}
	left := func() (n int) {
		if err := q.Prune(ctx, "0/20"); err != nil {
			t.Fatal(err)
		}
		if err := connect(t, dsn).QueryRow(ctx, `select count(*) from auth.hook_saves`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	exec(t, dsn, `update auth.hook_saves set created_at = now() - interval '9 days' where id > 0`)
	if left() != 1 {
		t.Fatal("a save still waiting was forgotten")
	}
	exec(t, dsn, `update auth.hook_saves set finished_at = now() where id > 0`)
	if left() != 1 {
		t.Fatal("a save just finished was forgotten")
	}
	exec(t, dsn, `update auth.hook_saves set finished_at = now() - interval '2 days', commit_lsn = '0/30' where id > 0`)
	if left() != 1 {
		t.Fatal("a save the change log has not passed was forgotten")
	}
	exec(t, dsn, `update auth.hook_saves set commit_lsn = '0/10' where id > 0`)
	if left() != 0 {
		t.Fatal("an old finished save was kept")
	}
}

func TestLiveASaveThatDoesNotFitLeavesNothingBehind(t *testing.T) {
	q, ctx := liveQueue(t), context.Background()
	q.limit = 250
	first, one := liveSave("0/10:a", 1)
	if err := q.Put(ctx, first, one); err != nil {
		t.Fatal(err)
	}
	second, many := liveSave("0/20:b", 9)
	if err := q.Put(ctx, second, many); !errors.Is(err, errQueueFull) {
		t.Fatalf("want the queue full, got %v", err)
	}
	if b, err := q.Backlog(ctx); err != nil || b.Saves != 1 {
		t.Fatalf("backlog %+v, %v", b, err)
	}
}

func TestLiveACallLargerThanAChunkComesBackWhole(t *testing.T) {
	q, ctx := liveQueue(t), context.Background()
	save, run := liveSave("0/10:a", 2)
	body := make([]byte, 0, 200<<10)
	for i := 0; len(body) < 190<<10; i++ {
		body = fmt.Appendf(body, "%x", i*2654435761)
	}
	run[1].Body = body
	if err := q.Put(ctx, save, run); err != nil {
		t.Fatal(err)
	}
	if err := q.Done(ctx, nextCall(t, q, save.lane), 0); err != nil {
		t.Fatal(err)
	}
	var chunks, largest int
	if err := connect(t, liveDSN(t)).QueryRow(ctx, `select count(*), max(length(data)) from auth.hook_save_parts`).Scan(&chunks, &largest); err != nil {
		t.Fatal(err)
	}
	if chunks < 2 || largest > chunkBytes {
		t.Fatalf("%d chunks, the largest %d bytes", chunks, largest)
	}
	if string(nextCall(t, q, save.lane).Body) != string(body) {
		t.Fatal("the call changed in the queue")
	}
	exec(t, liveDSN(t), `update auth.hook_save_parts set data = 'broken' where chunk = 0`)
	if nextCall(t, q, save.lane).unreadable == nil {
		t.Fatal("a damaged call should say so")
	}
}

func TestLiveTheQueueReportsALostConnection(t *testing.T) {
	q, ctx := liveQueue(t), context.Background()
	q.db.(*pgxpool.Pool).Close()
	save, run := liveSave("0/10:a", 1)
	_, lanes := q.Lanes(ctx)
	_, next := q.Next(ctx, save.lane)
	_, backlog := q.Backlog(ctx)
	for what, err := range map[string]error{
		"lanes": lanes, "put": q.Put(ctx, save, run), "next": next,
		"done": q.Done(ctx, &queuedCall{}, 0), "prune": q.Prune(ctx, "0/1"), "backlog": backlog,
	} {
		if err == nil {
			t.Errorf("%s gave no error", what)
		}
	}
}

func TestLiveTheListenerIsNotHandedItsOwnQueueBack(t *testing.T) {
	q, ctx, dsn := liveQueue(t), context.Background(), liveDSN(t)
	s := slot{conn: connect(t, dsn), name: "supatype_hooks_test_own_queue"}
	t.Cleanup(func() { _ = slot{conn: connect(t, dsn), name: s.name}.drop(context.Background()) })
	if err := s.ensure(ctx); err != nil {
		t.Fatal(err)
	}
	save, run := liveSave("0/10:a", 3)
	if err := q.Put(ctx, save, run); err != nil {
		t.Fatal(err)
	}
	last, err := s.peek(ctx, func(data []byte) error {
		if strings.Contains(string(data), "hook_save") {
			return fmt.Errorf("the queue's own write came back: %.200s", data)
		}
		return nil
	})
	if err != nil || last == "" {
		t.Fatalf("read up to %q, %v", last, err)
	}
}

// When the reader loses the lock another replica carries on, and only what was in flight is repeated.
func TestLiveAnotherReplicaCarriesOnWithTheQueue(t *testing.T) {
	w, cfg := queueSetup(t, false)
	reached, held := make(chan struct{}), make(chan struct{})
	w.hold = func(_ queueCall, n int) {
		if n == 4 {
			close(reached)
			<-held
		}
	}
	first, stopFirst := start(t, cfg)
	defer stopFirst()
	second := New(cfg)
	defer run(second)()
	importPosts(t, cfg.DSN, 2000)
	came(t, reached)
	exec(t, cfg.DSN, fmt.Sprintf(`SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND classid = %d AND objid = %d AND granted`, readerLockClass, readerLockID))
	w.waitFor(t, "the rest", atLeast(21))
	close(held)
	time.Sleep(500 * time.Millisecond)
	calls := w.snapshot()
	if len(calls) != 21 || calls[5].DeliveryID != calls[4].DeliveryID || calls[20].Part != 20 {
		t.Fatalf("want part 5 twice and then on to 20, got %d: %+v (roles %q, %q)", len(calls), calls, first.Status().Role, second.Status().Role)
	}
}

// Calls sent side by side are in memory together, so bulky saves take turns however few calls they are.
func TestLiveBulkySavesTakeTurns(t *testing.T) {
	q, ctx, dsn := liveQueue(t), context.Background(), liveDSN(t)
	for i := range 3 {
		save, run := liveSave(fmt.Sprintf("0/%d0:a", i+1), 1)
		if err := q.Put(ctx, save, run); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ bytes, want int }{{sideBySideBytes / 2, 2}, {sideBySideBytes + 1, 1}} {
		exec(t, dsn, fmt.Sprintf(`update auth.hook_saves set stored_bytes = %d where id > 0`, c.bytes))
		if calls, err := q.Next(ctx, posts); err != nil || len(calls) != c.want {
			t.Fatalf("saves of %d bytes: %d at once, want %d, %v", c.bytes, len(calls), c.want, err)
		}
	}
}

// cutOffDB is a database whose connection is lost while it answers a commit.
type cutOffDB struct{ txQuerier }

type cutOffTx struct{ pgx.Tx }

func (d cutOffDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.txQuerier.Begin(ctx)
	return cutOffTx{tx}, err
}

func (t cutOffTx) Commit(ctx context.Context) error {
	return errors.Join(t.Tx.Commit(ctx), io.ErrUnexpectedEOF)
}

func TestLiveACommitWithNoAnswerIsNeitherStoredNorRefused(t *testing.T) {
	q := liveQueue(t)
	save, run := liveSave("0/10:a", 1)
	if err := NewPGQueue(cutOffDB{q.db}).Put(context.Background(), save, run); !errors.Is(err, errUnsure) {
		t.Fatalf("want errUnsure, got %v", err)
	}
}

// A restored database can give a new save an old one's id, and a call recorded late must not clear it.
func TestLiveRecordingACallOfAnotherSaveClearsNothing(t *testing.T) {
	q, ctx := liveQueue(t), context.Background()
	save, run := liveSave("0/10:a", 1)
	if err := q.Put(ctx, save, run); err != nil {
		t.Fatal(err)
	}
	c := nextCall(t, q, save.lane)
	c.key = "0/99:b"
	if err := q.Done(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	if again := nextCall(t, q, save.lane); again.unreadable != nil || again.part != 0 {
		t.Fatalf("the save lost its call: %+v", again)
	}
}

func TestLiveTheNewestSaveIsTheLastOfItsTransaction(t *testing.T) {
	q, ctx := liveQueue(t), context.Background()
	for kind, key := range []string{"0/10:a", "0/10:b"} {
		save, run := liveSave(key, 1)
		save.kind = kind
		if err := q.Put(ctx, save, run); err != nil {
			t.Fatal(err)
		}
	}
	if lanes, err := q.Lanes(ctx); err != nil || len(lanes) != 1 || lanes[0].stored != (place{0x10, 1}) {
		t.Fatalf("lanes %+v, %v", lanes, err)
	}
}

// Two replicas can overlap for a moment when the reader lock moves, and finish the same call.
func TestLiveACallFinishedTwiceDoesNotSetTheSaveBack(t *testing.T) {
	q, ctx := liveQueue(t), context.Background()
	save, run := liveSave("0/10:a", 3)
	if err := q.Put(ctx, save, run); err != nil {
		t.Fatal(err)
	}
	first := nextCall(t, q, save.lane)
	tx, err := q.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	other := NewPGQueue(tx)
	for range 2 {
		if err := other.Done(ctx, nextCall(t, other, save.lane), 0); err != nil {
			t.Fatal(err)
		}
	}
	late := make(chan error, 1)
	go func() { late <- q.Done(ctx, first, 0) }()
	time.Sleep(300 * time.Millisecond)
	if err := errors.Join(tx.Commit(ctx), <-late); err != nil {
		t.Fatal(err)
	}
	if c := nextCall(t, q, save.lane); c.part != 2 || c.unreadable != nil {
		t.Fatalf("the save was set back: part %d, %v", c.part, c.unreadable)
	}
}
