package schedules

import (
	"context"
	"net"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// lockTable is the queue locks of one database, as several replicas see them.
type lockTable struct {
	mu     sync.Mutex
	holder map[string]*tableLocks
}

type tableLocks struct{ table *lockTable }

func (t *lockTable) replica() *tableLocks { return &tableLocks{t} }

func (l *tableLocks) Lock(_ context.Context, queue string) (bool, error) {
	l.table.mu.Lock()
	defer l.table.mu.Unlock()
	if l.table.holder[queue] == nil {
		l.table.holder[queue] = l
	}
	return l.table.holder[queue] == l, nil
}

func (l *tableLocks) Unlock(_ context.Context, queue string) {
	l.table.mu.Lock()
	defer l.table.mu.Unlock()
	if l.table.holder[queue] == l {
		delete(l.table.holder, queue)
	}
}

func (l *tableLocks) Close(context.Context) {
	l.table.mu.Lock()
	defer l.table.mu.Unlock()
	for queue, holder := range l.table.holder {
		if holder == l {
			delete(l.table.holder, queue)
		}
	}
}

func replicas(t *testing.T) (table *lockTable, old, next *queueRig, block chan struct{}) {
	t.Helper()
	table = &lockTable{holder: map[string]*tableLocks{}}
	old = newQueueRig(t, queueNamed("slow"), queueNamed("idle"))
	next = newQueueRig(t, queueNamed("slow"), queueNamed("idle"))
	old.d.locks, next.d.locks = table.replica(), table.replica()
	old.store.put("slow", "0:1")
	block = make(chan struct{})
	old.fns.block["slow-fn"] = block
	old.d.step(context.Background())
	eventually(t, "the old replica's call started", func() bool { return len(old.fns.made()) == 1 })
	next.store.put("slow", "0:2")
	next.store.put("idle", "0:3")
	return table, old, next, block
}

func calledFunctions(r *queueRig) []string {
	var out []string
	for _, call := range r.fns.made() {
		out = append(out, call.Function)
	}
	return out
}

func TestOnlyTheBusyQueueWaitsForAStoppingReplica(t *testing.T) {
	table, old, next, block := replicas(t)
	stopped := make(chan struct{})
	go func() { old.d.stop(); close(stopped) }()
	eventually(t, "the idle queue was let go", func() bool {
		table.mu.Lock()
		defer table.mu.Unlock()
		return table.holder["idle"] == nil
	})
	next.step()
	if got := calledFunctions(next); len(got) != 1 || got[0] != "idle-fn" {
		t.Fatalf("while the old batch ran the next replica called %v", got)
	}
	close(block)
	<-stopped
	next.step()
	if got := calledFunctions(next); len(got) != 2 || got[1] != "slow-fn" {
		t.Errorf("after it ended the next replica had called %v", got)
	}
}

func TestOnlyTheBusyQueueWaitsForAReplicaThatStoppedLeading(t *testing.T) {
	_, old, next, block := replicas(t)
	old.lead.setAlive(false)
	old.d.step(context.Background())
	next.step()
	if got := calledFunctions(next); len(got) != 1 || got[0] != "idle-fn" {
		t.Fatalf("the next replica called %v", got)
	}
	close(block)
	old.d.passes.Wait()
	next.step()
	if got := calledFunctions(next); len(got) != 2 {
		t.Errorf("the next replica had called %v", got)
	}
}

func lockDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("SUPATYPE_TEST_DSN")
	if dsn == "" {
		t.Skip("set SUPATYPE_TEST_DSN to run against Postgres")
	}
	return dsn
}

func TestEachQueuesLockIsHeldByOneReplica(t *testing.T) {
	ctx := context.Background()
	a, err := NewPgQueueLocks(lockDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewPgQueueLocks(lockDSN(t))
	defer a.Close(ctx)
	defer b.Close(ctx)
	take := func(l *PgQueueLocks, queue string) bool {
		held, err := l.Lock(ctx, queue)
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	if !take(a, "one") || take(b, "one") || !take(b, "two") || !take(a, "one") {
		t.Fatal("the locks are not one a queue")
	}
	a.Unlock(ctx, "one")
	if !take(b, "one") {
		t.Error("an unlocked queue could not be taken")
	}
	b.Close(ctx)
	if !take(a, "two") {
		t.Error("closing did not give the locks back")
	}
}

// deadPath forwards to the database until it is cut, after which bytes go nowhere and nothing closes.
func deadPath(t *testing.T, dsn string) (string, *atomic.Bool) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	cut := &atomic.Bool{}
	forward := func(to, from net.Conn) {
		buf := make([]byte, 4096)
		for {
			n, err := from.Read(buf)
			if err != nil {
				return
			}
			if !cut.Load() {
				_, _ = to.Write(buf[:n])
			}
		}
	}
	target := u.Host
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				_ = client.Close()
				continue
			}
			t.Cleanup(func() { _, _ = client.Close(), server.Close() })
			go forward(server, client)
			go forward(client, server)
		}
	}()
	u.Host = ln.Addr().String()
	return u.String(), cut
}

func TestCheckingALockOnADeadPathGivesUp(t *testing.T) {
	dsn, cut := deadPath(t, lockDSN(t))
	locks, err := NewPgQueueLocks(dsn)
	if err != nil {
		t.Fatal(err)
	}
	locks.timeout = 500 * time.Millisecond
	ctx := context.Background()
	if held, err := locks.Lock(ctx, "q"); err != nil || !held {
		t.Fatal(held, err)
	}
	cut.Store(true)
	start := time.Now()
	held, err := locks.Lock(ctx, "q")
	if held || err == nil || time.Since(start) > 4*time.Second {
		t.Errorf("held %v, err %v after %s", held, err, time.Since(start))
	}
}

func TestReceivesCannotStarveASettle(t *testing.T) {
	pool := scratchRunPool(t)
	mustRun(t, pool, queuesStandIn)
	mustRun(t, pool, `create or replace function queues.receive(queue text, member text, max_messages int default 10)
		returns table (id text, attempt int, message jsonb, sent_at timestamptz, visible_at timestamptz)
		language plpgsql security definer set search_path = '' as $$ begin perform pg_sleep(3); end $$`)
	store, err := OpenPgQueueStore(pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer store.pool.Close()
	var receives sync.WaitGroup
	for range 8 {
		receives.Go(func() { _, _ = store.Receive(context.Background(), "email", "m", 1) })
	}
	defer receives.Wait()
	time.Sleep(500 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := store.Settle(ctx, "email", "m", []Ack{{ID: "0:1", Kind: kindRenew}}); err != nil {
		t.Errorf("a renewal while eight receives ran: %v", err)
	}
}
