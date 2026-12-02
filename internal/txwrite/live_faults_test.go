package txwrite

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// breakOn is a pgx query tracer that closes the connection's socket when a statement it is told to watch
// starts, so that statement fails the way a database that went away mid-call does. It is how the error
// branches of the transaction path are made to run against a real database, deterministically: arm it, run
// the call, and the watched statement is the one that fails.
type breakOn struct {
	match func(sql string) bool
	armed atomic.Bool
	hits  atomic.Int32
	// skip is how many matching statements pass before the next one is broken.
	skip atomic.Int32
	seen atomic.Int32
}

func (b *breakOn) TraceQueryStart(ctx context.Context, conn *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if b.armed.Load() && b.match(strings.ToLower(strings.TrimSpace(d.SQL))) && b.seen.Add(1) > b.skip.Load() {
		b.hits.Add(1)
		_ = conn.PgConn().Conn().Close()
	}
	return ctx
}

func (*breakOn) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func contains(part string) func(string) bool {
	return func(sql string) bool { return strings.Contains(sql, part) }
}

// faultPool is a pool of one connection on dsn with the tracer installed. With checkOnConnect it has the
// path's own AfterConnect; without it the first call checks the login itself, which is what happens to a
// connection the pool handed over unchecked.
func faultPool(t *testing.T, l *live, dsn string, tr *breakOn, checkOnConnect bool) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	cfg.ConnConfig.Tracer = tr
	cfg.BeforeClose = forget
	if checkOnConnect {
		cfg.AfterConnect = CheckLogin
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Closed with the test that made it: the login allows 4 connections, and a pool left open for the
	// whole parent test would hold one for every subtest.
	t.Cleanup(pool.Close)
	return pool
}

func (l *live) begin(ex *Executor, readOnly bool) (*Tx, error) {
	return ex.Begin(context.Background(), l.identity(alice), BeginOptions{ReadOnly: readOnly, Method: "POST", Path: "/t"})
}

// Every statement Begin sends can fail, and each failure ends the call with the connection and the user's
// slot given back: the next call by the same user, on the same one-connection pool, runs.
func TestLiveBeginFailsCleanlyAtEachStatement(t *testing.T) {
	l := newLive(t)
	l.exec(`create or replace function auth.emit_hook_actor() returns void language sql as 'select 1'`,
		`grant execute on function auth.emit_hook_actor() to authenticated`)
	t.Cleanup(func() { l.exec(`drop function if exists auth.emit_hook_actor()`) })

	for name, match := range map[string]func(string) bool{
		"begin":           func(s string) bool { return strings.HasPrefix(s, "begin") },
		"reset":           func(s string) bool { return s == "reset all" },
		"settings":        contains("set_config($1, $2, true)"),
		"hook actor mark": contains("auth.emit_hook_actor()"),
	} {
		t.Run(name, func(t *testing.T) {
			l := l.sub(t)
			tr := &breakOn{match: match}
			ex := l.executor(faultPool(t, l, l.dataDSN, tr, true), func(c *Config) { c.AcquireTimeout = 5e9 })
			tx, err := l.begin(ex, false)
			if err != nil {
				t.Fatalf("an unarmed Begin failed: %v", err)
			}
			tx.Close()

			tr.armed.Store(true)
			if _, err := l.begin(ex, false); err == nil {
				t.Fatal("Begin succeeded although its statement failed")
			}
			if tr.hits.Load() == 0 {
				t.Fatal("the watched statement was never sent")
			}
			tr.armed.Store(false)
			tx, err = l.begin(ex, true)
			if err != nil {
				t.Fatalf("the next call, same user, same one connection pool: %v", err)
			}
			tx.Close()
		})
	}
}

// A connection handed over unchecked is checked by the first call. A login the check refuses is closed and
// answers unavailable, and a check that cannot run at all is an error that does not leak the slot.
func TestLiveAnUncheckedConnectionIsCheckedByTheFirstCall(t *testing.T) {
	l := newLive(t)
	refused := l.createLogin("p3tx_fault_super", "superuser")
	ex := l.executor(faultPool(t, l, refused, &breakOn{match: contains("never")}, false))
	_, err := l.begin(ex, false)
	var login *LoginError
	if !errors.As(err, &login) {
		t.Fatalf("want *LoginError, got %v", err)
	}

	for name, part := range map[string]string{"the login query": "pg_auth_members", "the role settings read": "pg_db_role_setting"} {
		t.Run(name, func(t *testing.T) {
			l := l.sub(t)
			tr := &breakOn{match: contains(part)}
			tr.armed.Store(true)
			ex := l.executor(faultPool(t, l, l.dataDSN, tr, false))
			if _, err := l.begin(ex, false); err == nil || tr.hits.Load() == 0 {
				t.Fatalf("Begin = %v after %d hits, want its failure", err, tr.hits.Load())
			}
		})
	}
}

// SetMethod, SetWrite, Commit and Close each report the failure of their own statement, and a transaction
// whose rollback or commit failed is destroyed, not returned to the pool.
func TestLiveATransactionWhoseConnectionDiesIsDestroyed(t *testing.T) {
	l := newLive(t)
	cases := map[string]struct {
		match func(string) bool
		run   func(*Tx) error
	}{
		"SetMethod": {contains("request.method"), func(tx *Tx) error { return tx.SetMethod(context.Background(), "PATCH") }},
		"SetWrite":  {contains("request.path"), func(tx *Tx) error { return tx.SetWrite(context.Background(), "PATCH", "/t") }},
		"Commit":    {func(s string) bool { return s == "commit" }, func(tx *Tx) error { return tx.Commit(context.Background()) }},
		"Close":     {func(s string) bool { return s == "rollback" }, func(tx *Tx) error { tx.Close(); return nil }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			l := l.sub(t)
			tr := &breakOn{match: c.match}
			pool := faultPool(t, l, l.dataDSN, tr, true)
			ex := l.executor(pool)
			tx, err := l.begin(ex, false)
			if err != nil {
				t.Fatal(err)
			}
			tr.armed.Store(true)
			err = c.run(tx)
			if name != "Close" && err == nil {
				t.Fatalf("%s succeeded although its statement failed", name)
			}
			tx.Close()
			tr.armed.Store(false)
			again, err := l.begin(ex, true)
			if err != nil {
				t.Fatalf("the next call must get a fresh connection: %v", err)
			}
			again.Close()
		})
	}
}

// A SQL tool call fails cleanly at each statement of the cursor: declare, fetch, close, commit. Each
// answer is an error, and the next call on the same one-connection pool runs.
func TestLiveReadFailsCleanlyAtEachStatement(t *testing.T) {
	l := newLive(t)
	fn := l.tool("faults_read", "", `select to_jsonb(g) from generate_series(1, 3) g`)
	for name, match := range map[string]func(string) bool{
		"declare": func(s string) bool { return strings.HasPrefix(s, "declare") },
		"fetch":   func(s string) bool { return strings.HasPrefix(s, "fetch") },
		"close":   func(s string) bool { return strings.HasPrefix(s, "close") },
		"commit":  func(s string) bool { return s == "commit" },
	} {
		t.Run(name, func(t *testing.T) {
			l := l.sub(t)
			tr := &breakOn{match: match}
			ex := l.executor(faultPool(t, l, l.dataDSN, tr, true))
			if _, err := l.read(ex, alice, fn); err != nil {
				t.Fatalf("an unarmed call failed: %v", err)
			}
			tr.armed.Store(true)
			if _, err := l.read(ex, alice, fn); err == nil || tr.hits.Load() == 0 {
				t.Fatalf("the call = %v after %d hits, want its failure", err, tr.hits.Load())
			}
			tr.armed.Store(false)
			if _, err := l.read(ex, alice, fn); err != nil {
				t.Fatalf("the next call: %v", err)
			}
		})
	}
}

// A bulk call fails cleanly at each statement it sends: the catalog reads, the key canonicalisation, the
// classification, the lock, the writes and the commit. None of them leaves a row behind.
func TestLiveUpsertFailsCleanlyAtEachStatement(t *testing.T) {
	l := newLive(t)
	tbl := l.task()
	noCols := tbl
	noCols.Columns = nil
	for name, c := range map[string]struct {
		match func(string) bool
		table Table
	}{
		"the column catalog": {contains("format_type"), noCols},
		"the unique catalog": {contains("pg_index"), noCols},
		"the key canon":      {contains("with ordinality"), tbl},
		"the classification": {func(s string) bool {
			return strings.Contains(s, "= any($1::text[]::") && !strings.HasSuffix(s, "for update")
		}, tbl},
		"the savepoint":     {func(s string) bool { return strings.HasPrefix(s, "savepoint") }, tbl},
		"the savepoint end": {func(s string) bool { return strings.HasPrefix(s, "release savepoint") }, tbl},
		"the lock":          {func(s string) bool { return strings.HasSuffix(s, "for update") }, tbl},
		"the insert":        {contains("insert into"), tbl},
		"the commit":        {func(s string) bool { return s == "commit" }, tbl},
		"the update":        {contains("update "), tbl},
		"the first begin":   {func(s string) bool { return strings.HasPrefix(s, "begin") }, tbl},
	} {
		t.Run(name, func(t *testing.T) {
			l := l.sub(t)
			tr := &breakOn{match: c.match}
			ex := l.executor(faultPool(t, l, l.dataDSN, tr, true))
			key := strings.ReplaceAll(name, " ", "_")
			l.mustUpsert(ex, alice, tbl, `{"external_id":"`+key+`","title":"seed"}`)
			tr.armed.Store(true)
			_, err := l.upsert(ex, alice, c.table, `{"external_id":"`+key+`","title":"a"}`, `{"external_id":"`+key+`_new","title":"b"}`)
			tr.armed.Store(false)
			if tr.hits.Load() == 0 {
				t.Fatalf("the call never sent %q", name)
			}
			if err == nil {
				t.Fatal("the call succeeded although a statement failed")
			}
			if got := l.count(c.table, `external_id like '`+key+`_new'`); got != "0" {
				t.Errorf("%s rows were left behind by a failed call", got)
			}
			if _, err := l.upsert(ex, alice, tbl, `{"external_id":"`+key+`_ok","title":"c"}`); err != nil {
				t.Errorf("the next call: %v", err)
			}
		})
	}
}
