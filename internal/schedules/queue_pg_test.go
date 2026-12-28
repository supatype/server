package schedules

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/supatype/server/internal/proxy"
)

// queuesStandIn is queues.config and the queues.* functions as Phase 33 section 4 shapes them, over a
// plain table: enough to prove the server's statements, its claims and its role. Run by hand against a
// throwaway database.
const queuesStandIn = `
create schema queues;
create table queues.config (queue text primary key, visibility interval, attempts int, backoff interval,
  retention interval, partitions int, handler jsonb);
create table queues.messages (id text primary key, queue text, body jsonb, member text, outcome text);
create table queues.seen_acks (acks jsonb);
create function queues.require_service() returns void language plpgsql set search_path = '' as $$
begin
  if coalesce(nullif(current_setting('request.jwt.claims', true), '')::jsonb ->> 'role', '') <> 'service_role' then
    raise exception 'refused' using errcode = '42501';
  end if;
end $$;
create function queues.receive(queue text, member text, max_messages int default 10)
returns table (id text, attempt int, message jsonb, sent_at timestamptz, visible_at timestamptz)
language plpgsql security definer set search_path = '' as $$
#variable_conflict use_column
begin
  perform queues.require_service();
  return query update queues.messages m set member = receive.member
    where m.id in (select x.id from queues.messages x where x.queue = receive.queue and x.member is null
                   and x.outcome is null order by x.id limit max_messages)
    returning m.id, 1, m.body, '2026-12-27 10:00:00+00'::timestamptz, now() + interval '30 seconds';
end $$;
create function queues.settle(queue text, member text, acks jsonb)
returns table (id text, error text) language plpgsql security definer set search_path = '' as $$
#variable_conflict use_column
begin
  perform queues.require_service();
  perform (a ->> 'after')::interval from jsonb_array_elements(acks) a;
  insert into queues.seen_acks values (acks);
  update queues.messages m set outcome = a ->> 'kind'
    from jsonb_array_elements(acks) a
    where m.id = a ->> 'id' and m.member = settle.member and a ->> 'kind' <> 'renew';
  return query select a ->> 'id', 'this member does not hold the record'::text from jsonb_array_elements(acks) a
    where not exists (select 1 from queues.messages m where m.id = a ->> 'id' and m.member = settle.member);
end $$;
create function queues.release(queue text, member text) returns int
language plpgsql security definer set search_path = '' as $$
declare n int;
begin
  perform queues.require_service();
  update queues.messages m set member = null where m.member = release.member and m.outcome is null;
  get diagnostics n = row_count;
  return n;
end $$;
revoke all on all functions in schema queues from public;
grant usage on schema queues to service_role;
grant execute on function queues.receive, queues.settle, queues.release to service_role;
revoke all on queues.config, queues.messages from public, anon, authenticated, service_role;
`

func mustRun(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

const emailQueue = `
insert into queues.config values ('email', '45 seconds', 5, '10 seconds', '7 days', 4,
  '{"function":"send-email","batch":2,"timeout":5000}'),
  ('quiet', '30 seconds', 5, '10 seconds', '7 days', 4, null);
insert into queues.messages (id, queue, body) values ('0:1', 'email', '{"n":12345678901234567890}'),
  ('0:2', 'email', '{}'), ('0:3', 'email', '{}');
`

func TestADatabaseWithNoQueuesSchemaHasNoQueues(t *testing.T) {
	pool := scratchRunPool(t)
	got, err := NewPgQueueStore(pool).Queues(context.Background())
	if err != nil || len(got) != 0 {
		t.Fatalf("queues = %v, %v", got, err)
	}
}

func TestTheQueueStoreSpeaksToTheQueuesSchemaAsTheServiceRole(t *testing.T) {
	pool := scratchRunPool(t)
	mustRun(t, pool, queuesStandIn+emailQueue)
	ctx := context.Background()
	store := NewPgQueueStore(pool)

	queues, err := store.Queues(ctx)
	want := []Queue{{
		Name: "email", Visibility: 45 * time.Second, Hold: 7 * 24 * time.Hour,
		Handler: QueueHandler{Function: "send-email", Batch: 2, Timeout: 5000},
	}}
	if err != nil || !reflect.DeepEqual(queues, want) {
		t.Fatalf("queues = %+v, %v", queues, err)
	}
	messages, err := store.Receive(ctx, "email", "m1", 2)
	// An update returns its rows in no promised order.
	slices.SortFunc(messages, func(a, b Message) int { return strings.Compare(a.ID, b.ID) })
	if err != nil || len(messages) != 2 || string(messages[0].Message) != `{"n": 12345678901234567890}` || messages[0].Attempt != 1 {
		t.Fatalf("receive = %+v, %v", messages, err)
	}
	refused, err := store.Settle(ctx, "email", "m1", []Ack{{ID: "0:1", Kind: kindAck}, {ID: "0:3", Kind: kindAck}})
	if err != nil || len(refused) != 1 || refused[0].ID != "0:3" {
		t.Fatalf("settle = %+v, %v", refused, err)
	}
	_, err = store.Settle(ctx, "email", "m1", []Ack{{ID: "0:2", Kind: kindRetry, After: "soon"}})
	if !isDataError(err) {
		t.Fatalf("a bad after = %v, want a data error", err)
	}
	if err := store.Release(ctx, "email", "m1"); err != nil {
		t.Fatal(err)
	}
	var free int
	if err := pool.QueryRow(ctx, "select count(*) from queues.messages where member is null and outcome is null").Scan(&free); err != nil || free != 2 {
		t.Fatalf("%d free, %v", free, err)
	}
}

func TestTheClaimsAndRoleEndWithTheTransaction(t *testing.T) {
	pool := scratchRunPool(t)
	mustRun(t, pool, queuesStandIn)
	cfg := pool.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	if err := NewPgQueueStore(one).Release(context.Background(), "email", "m"); err != nil {
		t.Fatal(err)
	}
	var left bool
	err = one.QueryRow(context.Background(), `select current_user <> session_user
		or coalesce(current_setting('request.jwt.claims', true), '') <> ''`).Scan(&left)
	if err != nil || left {
		t.Errorf("the service role stayed on the connection: %v %v", left, err)
	}
}

func TestOldRunsKeepNoDetailAndAQueueRunKeepsIts(t *testing.T) {
	pool := scratchRunPool(t)
	ctx := context.Background()
	st := NewPgRunStore(pool)
	now := time.Now()
	old, err := st.StartRun(ctx, "poll", TriggerTimer, now)
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.StartRun(ctx, "queue:email", TriggerQueue, now)
	if err != nil {
		t.Fatal(err)
	}
	detail := &RunDetail{IDs: []string{"0:1", "0:2"}, Acked: 1, Retried: 1}
	err = errors.Join(st.FinishRun(ctx, old, now, Result{Outcome: OutcomeOK}, 1),
		st.FinishRun(ctx, id, now, Result{Outcome: OutcomeOK, Detail: detail}, 1))
	if err != nil {
		t.Fatal(err)
	}
	timed, err1 := st.Runs(ctx, "poll", 10, 0)
	queued, err2 := st.Runs(ctx, "queue:email", 10, 0)
	if err1 != nil || err2 != nil || timed[0].Detail != nil || !reflect.DeepEqual(queued[0].Detail, detail) || queued[0].Trigger != "queue" {
		t.Errorf("timed %+v queued %+v %v %v", timed, queued, err1, err2)
	}
}

func TestTheNotifierHearsStampedTopicsAndReturnsWhenItsConnectionEnds(t *testing.T) {
	pool := scratchRunPool(t)
	connected, heard, ended := make(chan struct{}), make(chan string, 1), make(chan error, 1)
	n := PgNotifier{DSN: pool.Config().ConnString()}
	go func() {
		ended <- n.Listen(t.Context(), func() { close(connected) }, func(p string) { heard <- p })
	}()
	<-connected
	mustRun(t, pool, "select pg_notify('pg_topics_stamped', 'queues.email_q')")
	if got := <-heard; got != "queues.email_q" {
		t.Fatalf("heard %q", got)
	}
	mustRun(t, pool, `select pg_terminate_backend(pid) from pg_stat_activity
		where datname = current_database() and query = 'LISTEN pg_topics_stamped'`)
	select {
	case err := <-ended:
		if err == nil {
			t.Error("ended with no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still listening on a terminated connection")
	}
}

// The whole path on a real database: elect, read the config, receive, call, settle, record.
func TestTheServiceWorksAQueueOnADatabase(t *testing.T) {
	pool := scratchRunPool(t)
	mustRun(t, pool, queuesStandIn+emailQueue)
	var got seen
	invoker := answering(t, 200, `{"ack":["0:1","0:3"],"dead":[{"id":"0:2","reason":"no"}]}`, &got)
	dsn := pool.Config().ConnString()
	leader, err := NewPgLeader(dsn)
	if err != nil {
		t.Fatal(err)
	}
	svc := New(Deps{
		Manifest: func() *proxy.RouteManifest { return nil }, Leader: leader, Invoker: invoker, DSN: dsn,
		Tick: 50 * time.Millisecond, Queues: QueueDeps{Poll: 50 * time.Millisecond},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.Run(ctx); close(done) }()
	eventually(t, "both batches recorded", func() bool {
		runs, err := svc.Runs(context.Background(), "queue:email", 10, 0)
		return err == nil && len(runs) == 2 && runs[0].FinishedAt != nil && runs[1].FinishedAt != nil
	})
	cancel()
	<-done
	var outcomes string
	err = pool.QueryRow(context.Background(), "select string_agg(outcome, ',' order by id) from queues.messages").Scan(&outcomes)
	if err != nil || outcomes != "ack,dead,ack" {
		t.Errorf("outcomes %q, %v", outcomes, err)
	}
}

func TestTheQueueStoreSaysWhatItCouldNotDo(t *testing.T) {
	pool := scratchRunPool(t)
	exec := `create schema queues;
		create table queues.config (queue text, visibility interval, retention interval, handler jsonb);
		insert into queues.config values ('odd', '30 seconds', null, '{"batch":"ten"}')`
	mustRun(t, pool, exec)
	store, ctx := NewPgQueueStore(pool), context.Background()
	queues, err := store.Queues(ctx)
	if err != nil || len(queues) != 1 || queues[0].Handler != (QueueHandler{}) {
		t.Fatalf("a handler that does not read = %+v, %v", queues, err)
	}
	// No functions were made, and then no connection.
	_, received := store.Receive(ctx, "odd", "m", 1)
	_, settled := store.Settle(ctx, "odd", "m", []Ack{{ID: "0:1", Kind: kindAck}})
	released := store.Release(ctx, "odd", "m")
	mustRun(t, pool, "alter table queues.config drop column handler")
	_, unreadable := store.Queues(ctx)
	for name, err := range map[string]error{"receive": received, "settle": settled, "release": released, "queues": unreadable} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if (PgNotifier{DSN: "postgres://nobody@127.0.0.1:1/none"}).Listen(ctx, nil, nil) == nil {
		t.Error("listened with no server")
	}
}
