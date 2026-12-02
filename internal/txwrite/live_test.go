package txwrite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func (l *live) read(ex *Executor, sub string, fn pgx.Identifier, args ...Arg) (ReadResult, error) {
	l.t.Helper()
	return ex.Read(context.Background(), ReadCall{Identity: l.identity(sub), Function: fn, Args: args})
}

func (l *live) mustRead(ex *Executor, sub string, fn pgx.Identifier, args ...Arg) ReadResult {
	l.t.Helper()
	res, err := l.read(ex, sub, fn, args...)
	if err != nil {
		l.t.Fatalf("Read: %v", err)
	}
	return res
}

func answer(t *testing.T, err error) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("want *Error, got %v", err)
	}
	return e
}

// createLogin makes a login role for the test and drops it after.
func (l *live) createLogin(name, attrs string) string {
	l.t.Helper()
	l.exec(`drop role if exists `+name, fmt.Sprintf(`create role %s login password 'pw' %s`, name, attrs))
	l.t.Cleanup(func() { l.exec(`drop role if exists ` + name) })
	return dsnAs(l.t, l.dataDSN, name, "pw")
}

// T1: a data login that is a superuser, bypasses row rules, or cannot SET ROLE authenticated keeps the
// pool from opening, and an executor over such a pool answers 503 tx_path_unavailable.
func TestLiveT1RefusedLogins(t *testing.T) {
	l := newLive(t)
	cases := map[string]string{
		"superuser":     l.createLogin("p3tx_super", "superuser"),
		"bypassrls":     l.createLogin("p3tx_bypass", "bypassrls in role authenticated"),
		"cannot switch": l.createLogin("p3tx_plain", ""),
	}
	for name, dsn := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := OpenPool(context.Background(), dsn, 2); err == nil {
				t.Fatal("OpenPool must refuse this login")
			} else {
				var login *LoginError
				if !errors.As(err, &login) {
					t.Fatalf("want *LoginError, got %v", err)
				}
			}
			// A pool built without OpenPool's probe still refuses on first use.
			cfg, err := PoolConfig(dsn, 1)
			if err != nil {
				t.Fatal(err)
			}
			pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			fn := l.tool("t1_"+strings.ReplaceAll(name, " ", "_"), "", `select to_jsonb(1)`)
			_, rerr := New(Config{Pool: pool}).Read(context.Background(), ReadCall{Identity: l.identity(alice), Function: fn})
			if e := answer(t, rerr); e.Status != http.StatusServiceUnavailable || e.Code != CodeUnavailable {
				t.Fatalf("got %d %s", e.Status, e.Code)
			}
		})
	}
	// The login the design wants opens.
	l.pool(1)
}

// T2: the self-host editor login cannot switch to authenticated, which is why the path has a pool of
// its own (D1). It is also BYPASSRLS, so OpenPool refuses it for that too.
func TestLiveT2SelfHostEditorPoolIsRefused(t *testing.T) {
	l := newLive(t)
	l.exec(`alter role supatype_sql_editor password 'pw'`)
	dsn := dsnAs(t, l.dataDSN, "supatype_sql_editor", "pw")

	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	tx, _ := conn.Begin(context.Background())
	_, serr := tx.Exec(context.Background(), `set local role authenticated`)
	_ = tx.Rollback(context.Background())
	if serr == nil || !strings.Contains(serr.Error(), "permission denied to set role") {
		t.Fatalf("the editor must not be able to switch role, got %v", serr)
	}
	var login *LoginError
	if _, err := OpenPool(context.Background(), dsn, 1); !errors.As(err, &login) {
		t.Fatalf("OpenPool must refuse the editor login, got %v", err)
	}
}

// T3: a function that tries to drop the role switch reads nothing. On an admin pool it would read the
// whole table, unmasked.
func TestLiveT3RoleCannotBeUndoneFromInsideTheBody(t *testing.T) {
	l := newLive(t)
	l.exec(
		fmt.Sprintf(`create table %s.secret (id int primary key, v text)`, l.schema),
		fmt.Sprintf(`insert into %s.secret values (1, 'hidden')`, l.schema),
		fmt.Sprintf(`grant select on %s.secret to authenticated`, l.schema))
	fn := l.plpgsqlTool("t3", "", fmt.Sprintf(`begin
		perform pg_catalog.set_config('role', 'none', true);
		return query select to_jsonb(s) from %s.secret s;
	end;`, l.schema))
	res, err := l.read(l.executor(l.pool(1)), alice, fn)
	e := answer(t, err)
	if e.Status != http.StatusBadRequest || e.Code != CodeToolFailed || !strings.Contains(e.Message, "permission denied") {
		t.Fatalf("got %+v", e)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("rows leaked: %v", res.Rows)
	}
}

// T5: one connection, one cached statement, Alice then Bob read a masked field and each sees their own.
func TestLiveT5MasksHoldAcrossCallersOnOneConnection(t *testing.T) {
	l := newLive(t)
	s := l.schema
	l.exec(`create extension if not exists supatype_mask`,
		fmt.Sprintf(`create table %s.task (id int primary key, owner uuid, note text)`, s),
		fmt.Sprintf(`insert into %s.task values (1, '%s', 'alice-note'), (2, '%s', 'bob-note')`, s, alice, bob),
		fmt.Sprintf(`grant select on %s.task to authenticated`, s),
		fmt.Sprintf(`create function %s.can_read_task__note(t %s.task) returns boolean language sql stable as
			$$ select $1.owner = auth.uid() $$`, s, s),
		fmt.Sprintf(`security label for supatype on column %s.task.note is 'MASK READ %s.can_read_task__note'`, s, s))
	fn := l.tool("t5", "", fmt.Sprintf(`select to_jsonb(t) from %s.task t order by t.id`, s))
	pool := l.pool(1)
	ex := l.executor(pool)

	notes := func(sub string) map[int]any {
		out := map[int]any{}
		for _, r := range l.mustRead(ex, sub, fn).Rows {
			var row struct {
				ID   int `json:"id"`
				Note any `json:"note"`
			}
			if err := json.Unmarshal(r, &row); err != nil {
				t.Fatal(err)
			}
			out[row.ID] = row.Note
		}
		return out
	}
	for round := 0; round < 2; round++ {
		if got := notes(alice); got[1] != "alice-note" || got[2] != nil {
			t.Fatalf("round %d alice sees %v", round, got)
		}
		if got := notes(bob); got[1] != nil || got[2] != "bob-note" {
			t.Fatalf("round %d bob sees %v", round, got)
		}
	}
	if n := pool.Stat().NewConnsCount(); n != 1 {
		t.Fatalf("the test needs one connection, the pool opened %d", n)
	}
}

// T18 and R3.2: a million rows are not read; the cursor stops within a batch of the cap, and the
// connection goes back clean.
func TestLiveT18CursorStopsAtTheByteCap(t *testing.T) {
	l := newLive(t)
	fn := l.tool("t18", "", `select jsonb_build_object('i', g, 'pad', repeat('x', 70)) from generate_series(1, 1000000) g`)
	pool := l.pool(1)
	ex := l.executor(pool)
	const maxBytes = 131072

	res, err := ex.Read(context.Background(), ReadCall{Identity: l.identity(alice), Function: fn, MaxBytes: maxBytes, MaxRows: 2_000_000})
	if err != nil {
		t.Fatal(err)
	}
	rowLen := len(res.Rows[0])
	if !res.Cut {
		t.Fatal("the answer must say it was cut")
	}
	if bound := maxBytes/rowLen + fetchBatch; res.RowsRead > bound {
		t.Fatalf("read %d rows, more than %d", res.RowsRead, bound)
	}
	total := 0
	for _, r := range res.Rows {
		total += len(r)
	}
	if total > maxBytes {
		t.Fatalf("returned %d bytes, cap %d", total, maxBytes)
	}
	t.Logf("row %d bytes, %d returned, %d fetched of 1,000,000", rowLen, len(res.Rows), res.RowsRead)

	// CLOSE and COMMIT were clean, so the same connection serves the next call.
	if _, err := ex.Read(context.Background(), ReadCall{Identity: l.identity(alice), Function: fn, MaxBytes: 1024}); err != nil {
		t.Fatal(err)
	}
	if n := pool.Stat().NewConnsCount(); n != 1 {
		t.Fatalf("the connection was not reused: %d opened", n)
	}
}

// R3.3: a tool's own small cap cuts at that cap.
func TestLiveR33SmallCap(t *testing.T) {
	l := newLive(t)
	fn := l.tool("r33", "", `select jsonb_build_object('i', g) from generate_series(1, 1000) g`)
	res, err := l.executor(l.pool(1)).Read(context.Background(), ReadCall{Identity: l.identity(alice), Function: fn, MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, r := range res.Rows {
		total += len(r)
	}
	if !res.Cut || total > 1024 || total < 1024-30 {
		t.Fatalf("cut=%v total=%d rows=%d", res.Cut, total, len(res.Rows))
	}
}

// A result that fits the cap exactly is not reported cut.
func TestLiveFullResultIsNotCut(t *testing.T) {
	l := newLive(t)
	fn := l.tool("fits", "", `select jsonb_build_object('i', g) from generate_series(1, 5) g`)
	res := l.mustRead(l.executor(l.pool(1)), alice, fn)
	if res.Cut || len(res.Rows) != 5 || res.RowsRead != 5 {
		t.Fatalf("%+v", res)
	}
}

// T19: a call that fails mid-transaction leaves nothing on the connection for the next one.
func TestLiveT19NothingSurvivesOnTheConnection(t *testing.T) {
	l := newLive(t)
	boom := l.plpgsqlTool("t19", "", `begin raise exception 'boom'; end;`)
	pool := l.pool(1)
	ex := l.executor(pool)
	if _, err := l.read(ex, alice, boom); answer(t, err).Code != CodeToolFailed {
		t.Fatalf("got %v", err)
	}
	ok := l.tool("t19ok", "", `select to_jsonb(1)`)
	l.mustRead(ex, bob, ok)

	conn, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var same bool
	var claims, role, path *string
	if err := conn.QueryRow(context.Background(), `select current_user = session_user, nullif(current_setting('request.jwt.claims', true), ''),
		current_setting('role'), current_setting('search_path')`).Scan(&same, &claims, &role, &path); err != nil {
		t.Fatal(err)
	}
	if !same || claims != nil || *role != "none" || strings.Contains(*path, l.schema) {
		t.Fatalf("leftover: same=%v claims=%v role=%v path=%v", same, claims, *role, *path)
	}
	if n := pool.Stat().NewConnsCount(); n != 1 {
		t.Fatalf("the test needs one connection, got %d", n)
	}
}

// T20: through a transaction-mode pooler the path runs no named prepared statements. The DSN carries
// default_query_exec_mode=exec; the control shows the default mode does leave one.
func TestLiveT20NoNamedStatementsInExecMode(t *testing.T) {
	l := newLive(t)
	fn := l.tool("t20", "x int", `select to_jsonb(x)`)
	prepared := func(dsn string) int {
		pool := l.pool(1, dsn)
		ex := l.executor(pool)
		res := l.mustRead(ex, alice, fn, Arg{Value: []byte(`7`), Type: "integer"})
		if len(res.Rows) != 1 || string(res.Rows[0]) != "7" {
			t.Fatalf("rows = %s", res.Rows)
		}
		conn, err := pool.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		var n int
		if err := conn.QueryRow(context.Background(), `select count(*) from pg_prepared_statements where name <> ''`,
			pgx.QueryExecModeSimpleProtocol).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := prepared(l.dataDSN + sep(l.dataDSN) + "default_query_exec_mode=exec"); n != 0 {
		t.Fatalf("exec mode left %d named statements", n)
	}
	if n := prepared(l.dataDSN); n == 0 {
		t.Fatal("control: the default mode should have cached a statement, so the exec-mode result proves nothing")
	}
}

func sep(dsn string) string {
	if strings.Contains(dsn, "?") {
		return "&"
	}
	return "?"
}

// T27: a bigint above 2^53 and a numeric(20,6) keep every digit, as an argument and in the answer.
func TestLiveT27BigNumbersKeepEveryDigit(t *testing.T) {
	l := newLive(t)
	l.exec(
		fmt.Sprintf(`create table %s.big (id bigint primary key, amount numeric(20,6))`, l.schema),
		fmt.Sprintf(`insert into %s.big values (9007199254740993, 12345678901234.123456)`, l.schema),
		fmt.Sprintf(`grant select on %s.big to authenticated`, l.schema))
	fn := l.tool("t27", "i bigint", fmt.Sprintf(`select to_jsonb(b) from %s.big b where b.id = i`, l.schema))
	res := l.mustRead(l.executor(l.pool(1)), alice, fn, Arg{Value: []byte(`9007199254740993`), Type: "bigint"})
	if len(res.Rows) != 1 {
		t.Fatalf("rows = %s", res.Rows)
	}
	for _, digits := range []string{"9007199254740993", "12345678901234.123456"} {
		if !strings.Contains(string(res.Rows[0]), digits) {
			t.Errorf("%s lost digits: %s", digits, res.Rows[0])
		}
	}
}

// T29: a push that alters a table between two calls on one connection does not break the second.
func TestLiveT29SchemaChangeBetweenCalls(t *testing.T) {
	l := newLive(t)
	l.exec(fmt.Sprintf(`create table %s.thing (id int primary key)`, l.schema),
		fmt.Sprintf(`insert into %s.thing values (1)`, l.schema),
		fmt.Sprintf(`grant select on %s.thing to authenticated`, l.schema))
	fn := l.tool("t29", "", fmt.Sprintf(`select to_jsonb(t) from %s.thing t`, l.schema))

	// Control: a statement cached by pgx, run in a transaction on both sides of an ALTER, is the hazard
	// (pgx retries a failed cached plan only outside one), so this test can fail.
	ctrl, err := pgx.Connect(context.Background(), l.adminDS)
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close(context.Background())
	cached := fmt.Sprintf(`select * from %s.thing`, l.schema)
	inTx := func() error {
		tx, err := ctrl.Begin(context.Background())
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		rows, err := tx.Query(context.Background(), cached)
		if err != nil {
			return err
		}
		rows.Close()
		return rows.Err()
	}
	if err := inTx(); err != nil {
		t.Fatal(err)
	}
	pool := l.pool(1)
	ex := l.executor(pool)
	first := l.mustRead(ex, alice, fn)
	l.exec(fmt.Sprintf(`alter table %s.thing add column extra text default 'x'`, l.schema))
	if err := inTx(); err == nil || !strings.Contains(err.Error(), "cached plan must not change result type") {
		t.Fatalf("control: want the cached-plan error, got %v", err)
	}
	second := l.mustRead(ex, alice, fn)
	if len(first.Rows) != 1 || len(second.Rows) != 1 || !strings.Contains(string(second.Rows[0]), "extra") {
		t.Fatalf("first=%s second=%s", first.Rows, second.Rows)
	}
	if n := pool.Stat().NewConnsCount(); n != 1 {
		t.Fatalf("the test needs one connection, got %d", n)
	}
}

// T30: without auth.emit_hook_actor() the call works and warns once per connection; with it, the
// function runs after the settings, so it sees the caller.
func TestLiveT30HookActor(t *testing.T) {
	l := newLive(t)
	fn := l.tool("t30", "", `select to_jsonb(1)`)

	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	logrus.SetLevel(logrus.WarnLevel)

	pool := l.pool(1)
	ex := l.executor(pool)
	l.mustRead(ex, alice, fn)
	l.mustRead(ex, alice, fn)
	warned := 0
	for _, e := range hook.AllEntries() {
		if strings.Contains(e.Message, "emit_hook_actor") {
			warned++
		}
	}
	if warned != 1 {
		t.Fatalf("want one warning for the one connection, got %d", warned)
	}

	l.exec(`create or replace function auth.emit_hook_actor() returns void language plpgsql as
		   $$ begin perform set_config('p3tx.actor_seen', concat_ws('/', current_setting('request.jwt.claims', true)::jsonb ->> 'sub',
		        current_setting('request.method', true), current_setting('request.headers', true)::jsonb ->> 'x-supatype-via', current_user), true); end $$`,
		`grant execute on function auth.emit_hook_actor() to authenticated`)
	t.Cleanup(func() { l.exec(`drop function if exists auth.emit_hook_actor()`) })
	seen := l.tool("t30seen", "", `select to_jsonb(current_setting('p3tx.actor_seen', true))`)
	res := l.mustRead(l.executor(l.pool(1)), alice, seen)
	if len(res.Rows) != 1 || string(res.Rows[0]) != `"`+alice+`/GET/mcp/authenticated"` {
		t.Fatalf("the pre-request function must run after the settings, as the caller: %s", res.Rows)
	}
}

// R3.1: a slow body is cut at the statement timeout and the connection goes back to the pool.
func TestLiveR31SlowToolTimesOut(t *testing.T) {
	l := newLive(t)
	slow := l.tool("r31", "", `select to_jsonb(1) from (select pg_sleep(10)) s`)
	ok := l.tool("r31ok", "", `select to_jsonb(1)`)
	pool := l.pool(1)
	ex := l.executor(pool)
	start := time.Now()
	_, err := l.read(ex, alice, slow)
	took := time.Since(start)
	if e := answer(t, err); e.Status != http.StatusGatewayTimeout || e.Code != CodeTimeout {
		t.Fatalf("got %+v", e)
	}
	if took < 4*time.Second || took > 8*time.Second {
		t.Fatalf("timeout after %s, want about 5s", took)
	}
	l.mustRead(ex, alice, ok)
	if n := pool.Stat().NewConnsCount(); n != 1 {
		t.Fatalf("the connection was not returned: %d opened", n)
	}
}

// R7.1: a hostile argument is a value. It matches nothing and the table survives.
func TestLiveR71HostileArgument(t *testing.T) {
	l := newLive(t)
	l.exec(fmt.Sprintf(`create table %s.task (id int primary key, title text)`, l.schema),
		fmt.Sprintf(`insert into %s.task values (1, 'real')`, l.schema),
		fmt.Sprintf(`grant select on %s.task to authenticated`, l.schema))
	fn := l.tool("r71", "q text", fmt.Sprintf(`select to_jsonb(t) from %s.task t where t.title = q`, l.schema))
	ex := l.executor(l.pool(1))
	hostile := []byte(`"'; drop table ` + l.schema + `.task; --"`)
	if res := l.mustRead(ex, alice, fn, Arg{Value: hostile, Type: "text"}); len(res.Rows) != 0 {
		t.Fatalf("rows = %s", res.Rows)
	}
	if got := l.scalar(fmt.Sprintf(`select count(*)::text from %s.task`, l.schema)); got != "1" {
		t.Fatalf("the table changed: %s rows", got)
	}
	if res := l.mustRead(ex, alice, fn, Arg{Value: []byte(`"real"`), Type: "text"}); len(res.Rows) != 1 {
		t.Fatalf("a normal value finds the row, got %s", res.Rows)
	}
}

// READ ONLY stops what Postgres's own STABLE check cannot see: nextval() runs inside a STABLE function.
func TestLiveReadOnlyStopsHiddenWrites(t *testing.T) {
	l := newLive(t)
	l.exec(fmt.Sprintf(`create sequence %s.seq`, l.schema), fmt.Sprintf(`grant usage on sequence %s.seq to authenticated`, l.schema))
	fn := l.tool("ro", "", fmt.Sprintf(`select to_jsonb(nextval('%s.seq'))`, l.schema))
	_, err := l.read(l.executor(l.pool(1)), alice, fn)
	if e := answer(t, err); e.Code != CodeToolFailed || !strings.Contains(e.Message, "read-only transaction") {
		t.Fatalf("got %+v", e)
	}
	if got := l.scalar(fmt.Sprintf(`select is_called::text from %s.seq`, l.schema)); got != "false" {
		t.Fatalf("a read advanced the sequence")
	}
}

// A STABLE plpgsql body that writes through EXECUTE is refused by the database itself.
func TestLiveStableBodyCannotWrite(t *testing.T) {
	l := newLive(t)
	l.exec(fmt.Sprintf(`create table %s.task (id int primary key)`, l.schema),
		fmt.Sprintf(`grant select, insert on %s.task to authenticated`, l.schema))
	fn := l.plpgsqlTool("stw", "", fmt.Sprintf(`begin execute 'insert into %s.task values (1)'; return query select to_jsonb(1); end;`, l.schema))
	_, err := l.read(l.executor(l.pool(1)), alice, fn)
	if e := answer(t, err); e.Code != CodeToolFailed || !strings.Contains(e.Message, "non-volatile") {
		t.Fatalf("got %+v", e)
	}
	if got := l.scalar(fmt.Sprintf(`select count(*)::text from %s.task`, l.schema)); got != "0" {
		t.Fatalf("a read wrote %s rows", got)
	}
}
