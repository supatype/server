package schedules

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func workerAt(url string) *FunctionInvoker {
	return &FunctionInvoker{Resolve: func(function string) (string, error) {
		return url + "/functions/v1/" + function, nil
	}}
}

func batchOf(function string, timeout time.Duration) BatchCall {
	return BatchCall{Job: "queue:q", Function: function, Timeout: timeout, Body: []byte(`{}`)}
}

func TestOnlyACallThatNeverGotThereIsUnreached(t *testing.T) {
	gone, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := gone.Addr().String()
	_ = gone.Close()
	res, _ := workerAt("http://"+address).InvokeBatch(context.Background(), batchOf("x", time.Second))
	if !res.Unreached || res.Outcome != OutcomeUnavailable {
		t.Errorf("nothing listening: %+v", res)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()
	res, _ = workerAt(slow.URL).InvokeBatch(context.Background(), batchOf("x", 100*time.Millisecond))
	if res.Unreached || res.Outcome != OutcomeUnavailable {
		t.Errorf("a function that ran too long: %+v", res)
	}
}

func TestAProbeAsksForTheWorkersListAndRunsNothing(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"data":[{"name":"send-email"}]}`))
	}))
	defer worker.Close()
	inv := workerAt(worker.URL)
	if err := inv.Probe(context.Background(), "send-email"); err != nil {
		t.Errorf("a function the worker has: %v", err)
	}
	if err := inv.Probe(context.Background(), "gone"); err == nil {
		t.Error("a function the worker does not have was reported as callable")
	}
	for _, a := range asked {
		if a != "GET /functions/v1/_functions" {
			t.Errorf("the probe asked %s", a)
		}
	}
}

func TestAProbeOfAWorkerWithoutAListTakesItAsThere(t *testing.T) {
	worker := httptest.NewServer(http.NotFoundHandler())
	if err := workerAt(worker.URL).Probe(context.Background(), "x"); err != nil {
		t.Errorf("no list route: %v", err)
	}
	worker.Close()
	if err := workerAt(worker.URL).Probe(context.Background(), "x"); err == nil {
		t.Error("a worker that is gone was reported as callable")
	}
}

func TestAHandlerCallFollowsNoRedirect(t *testing.T) {
	var followed bool
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed = true
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer worker.Close()
	res, _ := workerAt(worker.URL).InvokeBatch(context.Background(), batchOf("x", time.Second))
	if followed || res.Outcome != OutcomeRejected || res.Status != http.StatusTemporaryRedirect {
		t.Errorf("followed = %v, result = %+v", followed, res)
	}
}

func TestTheQueuePoolIsSmall(t *testing.T) {
	for dsn, want := range map[string]int32{
		"postgres://u:p@127.0.0.1:1/db":                   4,
		"postgres://u:p@127.0.0.1:1/db?pool_max_conns=2":  2,
		"postgres://u:p@127.0.0.1:1/db?pool_max_conns=50": 4,
	} {
		store, err := OpenPgQueueStore(dsn)
		if err != nil {
			t.Fatal(err)
		}
		if got := store.pool.Config().MaxConns; got != want {
			t.Errorf("%s: %d connections, want %d", dsn, got, want)
		}
		store.pool.Close()
	}
}

// sharedLock is one advisory lock that several dispatchers ask for.
type sharedLock struct {
	mu   sync.Mutex
	held bool
}

type sharedLease struct{ lock *sharedLock }

func (l *sharedLock) TryAcquire(context.Context) (Lease, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held {
		return nil, nil
	}
	l.held = true
	return &sharedLease{l}, nil
}

func (*sharedLease) Alive(context.Context) bool { return true }

func (s *sharedLease) Release(context.Context) {
	s.lock.mu.Lock()
	defer s.lock.mu.Unlock()
	s.lock.held = false
}

func TestTheNextReplicaWaitsForTheLastOnesBatch(t *testing.T) {
	lock := &sharedLock{}
	old := newQueueRig(t, queueNamed("email"))
	next := newQueueRig(t, queueNamed("email"))
	old.d.leader, next.d.leader = lock, lock
	old.store.put("email", "0:1")
	next.store.put("email", "0:2")
	block := make(chan struct{})
	old.fns.block["email-fn"] = block
	old.d.step(context.Background())
	eventually(t, "the old replica's call started", func() bool { return len(old.fns.made()) == 1 })

	old.lead.setAlive(false)
	old.d.step(context.Background())
	next.step()
	if len(next.fns.made()) != 0 {
		t.Fatal("two replicas worked one queue at once")
	}
	close(block)
	old.d.passes.Wait()
	old.d.step(context.Background())
	next.step()
	if len(next.fns.made()) != 1 {
		t.Errorf("the next replica made %d calls once the last one's batch ended", len(next.fns.made()))
	}
}

func TestAStoppingReplicaGivesTheQueuesUpAfterTheDrain(t *testing.T) {
	lock := &sharedLock{}
	r := newQueueRig(t, queueNamed("email"))
	r.d.leader = lock
	r.step()
	r.d.stop()
	if lock.held {
		t.Error("the lock was kept")
	}
}

func TestAHandlerThatCannotBeReadIsStillProtectedAndNotWorked(t *testing.T) {
	q := queueNamed("email")
	q.Unreadable, q.Handler = true, QueueHandler{Function: "send-email"}
	r := newQueueRig(t, q)
	r.store.put("email", "0:1")
	r.step()
	if len(r.fns.made()) != 0 || r.store.receives["email"] != 0 || errorsLogged(r, "cannot be read") != 1 {
		t.Errorf("calls %d receives %d", len(r.fns.made()), r.store.receives["email"])
	}
}

func TestTheClockClosesRunsNobodyWillFinish(t *testing.T) {
	runs := &fakeRunStore{}
	now := at(t, "2026-12-12T10:00:00Z")
	s := New(Deps{Runs: runs, Now: func() time.Time { return now }, Off: "not needed"})
	s.pruneRuns(context.Background(), now)
	if len(runs.staleCalls) != 1 || !runs.staleCalls[0].Equal(now.Add(-24*time.Hour)) {
		t.Errorf("closed %v", runs.staleCalls)
	}
}

func TestStaleRunsAreClosedAndAQueueKeepsTenThousand(t *testing.T) {
	pool := scratchRunPool(t)
	runs, ctx, now := NewPgRunStore(pool), context.Background(), time.Now()
	mustRun(t, pool, `insert into integrations.job_runs (job_name, trigger_kind, status, started_at, finished_at)
		select n, 'queue', 'ok', now(), now() from (values ('queue:a'), ('queue:b'), ('nightly')) j(n),
		generate_series(1, 10005) where n <> 'queue:b' or generate_series <= 3`)
	mustRun(t, pool, `insert into integrations.job_runs (job_name, trigger_kind, status, started_at)
		values ('queue:c', 'queue', 'running', now() - interval '25 hours'), ('queue:c', 'queue', 'running', now())`)
	if err := runs.CloseStale(ctx, now.Add(-24*time.Hour), now); err != nil {
		t.Fatal(err)
	}
	if err := runs.PruneRuns(ctx, now.Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `select job_name || ' ' || status || ' ' || count(*) from integrations.job_runs
		group by job_name, status order by 1`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		got = append(got, line)
	}
	want := "nightly ok 10005|queue:a ok 10000|queue:b ok 3|queue:c running 1|queue:c unavailable 1"
	if strings.Join(got, "|") != want {
		t.Errorf("rows = %v", got)
	}
}

func TestADelayIsReadByTheDatabaseAndCapped(t *testing.T) {
	if os.Getenv("SUPATYPE_TEST_DSN") == "" {
		t.Skip("set SUPATYPE_TEST_DSN to run against Postgres")
	}
	store := NewPgQueueStore(scratchRunPool(t))
	for after, want := range map[string]string{
		"1 minute": "60.000000 seconds", "2 days": "3600.000000 seconds", "0 seconds": "0.000000 seconds",
		"infinity": "", "-1 second": "", "soon": "", "100000000 years": "3600.000000 seconds",
	} {
		got, ok, err := store.Delay(context.Background(), after, time.Hour)
		if err != nil || got != want || ok != (want != "") {
			t.Errorf("%q = %q, %v, %v", after, got, ok, err)
		}
	}
}

func TestAHandlerThatIsNotTheRightShapeKeepsItsFunctionName(t *testing.T) {
	pool := scratchRunPool(t)
	mustRun(t, pool, `create schema queues; create table queues.config (queue text primary key,
		visibility interval, retention interval, handler jsonb);
		insert into queues.config values ('a', '30 seconds', '1 day', '{"function":"fa","batch":"ten"}'),
		('b', '30 seconds', '1 day', '"fb"'), ('c', '30 seconds', null, '{"function":"fc"}'),
		('d', '30 seconds', '1 day', 'null')`)
	queues, err := NewPgQueueStore(pool).Queues(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(queues)
	if len(queues) != 3 || !queues[0].Unreadable || queues[0].Handler.Function != "fa" ||
		!queues[1].Unreadable || queues[1].Handler.Function != "fb" || queues[2].Unreadable ||
		queues[0].Hold != 24*time.Hour || queues[2].Hold != 0 {
		t.Errorf("queues = %s", got)
	}
}

func TestAMessageOverTheCapIsReadWithoutItsBody(t *testing.T) {
	pool := scratchRunPool(t)
	mustRun(t, pool, queuesStandIn)
	mustRun(t, pool, `insert into queues.messages (id, queue, body) values
		('0:1', 'email', jsonb_build_object('text', repeat('x', 5 * 1048576))), ('0:2', 'email', '{}')`)
	got, err := NewPgQueueStore(pool).Receive(context.Background(), "email", "m", 2)
	if err != nil || len(got) != 2 {
		t.Fatalf("%d messages, %v", len(got), err)
	}
	for _, m := range got {
		if big := m.ID == "0:1"; m.Oversize != big || (len(m.Message) == 0) != big {
			t.Errorf("%s: oversize %v, %d bytes", m.ID, m.Oversize, len(m.Message))
		}
	}
}
