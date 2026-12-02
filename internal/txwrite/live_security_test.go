package txwrite

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// M1: the data login is a member of the app role and of nothing else. A login that is also a member of
// any other role is refused, whatever the options of the grant, because Postgres checks SET ROLE against
// the session user and a helper inside a call could otherwise switch to service_role.
func TestLiveM1LoginWithAnyOtherMembershipIsRefused(t *testing.T) {
	l := newLive(t)
	l.exec(`drop role if exists p3tx_bypassgrp`, `create role p3tx_bypassgrp nologin bypassrls`)
	t.Cleanup(func() { l.exec(`drop role if exists p3tx_bypassgrp`) })

	cases := map[string]string{
		"service_role":                            l.createLogin("p3tx_m1_service", "in role authenticated, service_role"),
		"anon":                                    l.createLogin("p3tx_m1_anon", "in role authenticated, anon"),
		"inherit only, no set":                    l.createLogin("p3tx_m1_inherit", "in role authenticated"),
		"admin option only, no set":               l.createLogin("p3tx_m1_admin", "in role authenticated"),
		"a role with no privileges":               l.createLogin("p3tx_m1_plain", "in role authenticated"),
		"bypassrls reached through authenticated": l.createLogin("p3tx_m1_via", "in role authenticated"),
	}
	l.exec(
		`grant service_role to p3tx_m1_inherit with inherit true, set false`,
		`grant service_role to p3tx_m1_admin with admin true, inherit false, set false`,
		`create role p3tx_m1_nothing nologin`,
		`grant p3tx_m1_nothing to p3tx_m1_plain with inherit false, set false`,
		`grant p3tx_bypassgrp to authenticated with set true, inherit false`,
	)
	t.Cleanup(func() {
		l.exec(`revoke p3tx_bypassgrp from authenticated`, `drop role if exists p3tx_m1_nothing`)
	})
	for name, dsn := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := OpenPool(context.Background(), dsn, 1)
			var login *LoginError
			if !errors.As(err, &login) {
				t.Fatalf("OpenPool must refuse a login with this membership, got %v", err)
			}
			t.Log(login.Reason)
		})
	}
}

// M1: what is allowed. The dedicated login opens, and so does one whose app role belongs to a harmless
// group, which is the app role's own business and not the login's.
func TestLiveM1TheDedicatedLoginAndAHarmlessGroupOpen(t *testing.T) {
	l := newLive(t)
	l.pool(1)

	dsn := l.createLogin("p3tx_m1_ok", "in role authenticated")
	l.exec(`drop role if exists p3tx_m1_group`, `create role p3tx_m1_group nologin`, `grant p3tx_m1_group to authenticated with set true, inherit true`)
	t.Cleanup(func() { l.exec(`revoke p3tx_m1_group from authenticated`, `drop role if exists p3tx_m1_group`) })
	if _, err := OpenPool(context.Background(), dsn, 1); err != nil {
		t.Fatalf("a login whose app role belongs to a harmless group must open: %v", err)
	}
}

// M1 end to end: a helper that runs inside a call cannot become service_role, because the login that
// runs it has no way to. Against a login that did have the membership the same helper succeeds, which
// is the reason the check refuses it.
func TestLiveM1AHelperCannotSwitchToServiceRole(t *testing.T) {
	l := newLive(t)
	fn := l.plpgsqlTool("m1_switch", "", `begin perform set_config('role', 'service_role', true); return query select to_jsonb(current_user::text); end`)
	_, err := l.read(l.executor(l.pool(1)), alice, fn)
	e := answer(t, err)
	if e.Code != CodeToolFailed || !strings.Contains(e.Message, "permission denied") {
		t.Fatalf("got %d %s %q, want tool_failed permission denied", e.Status, e.Code, e.Message)
	}
}

// L2: a setting project code makes at session level does not reach the next caller's transaction on the
// same connection. The pool has one connection, so the second call is certain to reuse it.
func TestLiveL2SessionSettingsDoNotLeakIntoTheNextCaller(t *testing.T) {
	l := newLive(t)
	set := l.plpgsqlTool("l2_set", "", `begin perform set_config('app.tenant', 'alices-tenant', false); return query select to_jsonb(1); end`)
	get := l.tool("l2_get", "", `select to_jsonb(coalesce(nullif(current_setting('app.tenant', true), ''), 'unset'))`)
	pool := l.pool(1)
	ex := l.executor(pool)

	if _, err := l.read(ex, alice, set); err != nil {
		t.Fatal(err)
	}
	res, err := l.read(ex, bob, get)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(res.Rows[0]); got != `"unset"` {
		t.Fatalf("bob read app.tenant = %s: alice's session setting leaked", got)
	}
	if n := pool.Stat().NewConnsCount(); n != 1 {
		t.Fatalf("%d connections opened, so the test did not reuse one", n)
	}
}

// M5: one user holds one connection. A second concurrent call by the same user waits out the acquire
// timeout and answers 503 busy with Retry-After, and another user is served meanwhile from the same pool.
func TestLiveM5OneConnectionPerUser(t *testing.T) {
	l := newLive(t)
	slow := l.tool("m5_slow", "", `select to_jsonb(pg_sleep(1.5)::text)`)
	quick := l.tool("m5_quick", "", `select to_jsonb(1)`)
	pool := l.pool(4)
	ex := l.executor(pool, func(c *Config) { c.AcquireTimeout = 300 * time.Millisecond })

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); _, errs[i] = l.read(ex, alice, slow) }()
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := l.read(ex, bob, quick); err != nil {
		t.Errorf("another user must still be served while alice holds her connection: %v", err)
	}
	wg.Wait()

	if errs[0] != nil {
		t.Errorf("the first call: %v", errs[0])
	}
	e := answer(t, errs[1])
	if e.Status != http.StatusServiceUnavailable || e.Code != CodeBusy || e.RetryAfter != 1 {
		t.Errorf("the second call: %d %s retry %d, want 503 busy retry 1", e.Status, e.Code, e.RetryAfter)
	}
	if _, err := l.read(ex, alice, quick); err != nil {
		t.Errorf("alice must be served again once her call ended: %v", err)
	}
	if n := pool.Stat().NewConnsCount(); n > 2 {
		t.Errorf("%d connections opened for three users' calls", n)
	}
}

// L5: a cap above the ceiling is read to the ceiling, and a small cap reads a small batch, not a hundred
// rows of whatever width.
func TestLiveL5CapsAreClampedAndBatchesFollowThem(t *testing.T) {
	l := newLive(t)
	wide := l.tool("l5_wide", "", `select jsonb_build_object('i', g, 'pad', repeat('x', 2000)) from generate_series(1, 5000) g`)
	ex := l.executor(l.pool(1))

	res, err := ex.Read(context.Background(), ReadCall{Identity: l.identity(alice), Function: wide, MaxBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, r := range res.Rows {
		total += len(r)
	}
	if total > MaxOutputBytes || !res.Cut {
		t.Fatalf("returned %d bytes cut=%v, want at most %d and cut", total, res.Cut, MaxOutputBytes)
	}

	small, err := ex.Read(context.Background(), ReadCall{Identity: l.identity(alice), Function: wide, MaxBytes: 4500})
	if err != nil {
		t.Fatal(err)
	}
	if len(small.Rows) != 2 || small.RowsRead > 4 {
		t.Fatalf("rows %d read %d, want 2 returned and at most 4 read for a 4500 byte cap of 2000 byte rows", len(small.Rows), small.RowsRead)
	}
}
