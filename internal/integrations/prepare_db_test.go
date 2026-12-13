package integrations

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/serverdb"
)

// The migrations name these roles. The Postgres image creates them; a plain test server does not.
const ensureRolesSQL = `do $$
declare r text;
begin
  foreach r in array array['anon', 'authenticated', 'service_role'] loop
    if not exists (select 1 from pg_roles where rolname = r) then
      execute format('create role %I nologin', r);
    end if;
  end loop;
end $$`

// scratchDSN creates a database of its own on SUPATYPE_TEST_DSN (a superuser) and returns its DSN. It
// holds the integrations schema, as the Postgres image provides it, when withSchema is set. The
// database is dropped afterwards.
func scratchDSN(t *testing.T, withSchema bool) string {
	t.Helper()
	dsn := os.Getenv("SUPATYPE_TEST_DSN")
	if dsn == "" {
		t.Skip("set SUPATYPE_TEST_DSN (a superuser) to run the integrations service against Postgres")
	}
	name := fmt.Sprintf("st_integrations_svc_%d", time.Now().UnixNano())
	adminExec(t, dsn, "CREATE DATABASE "+name)
	t.Cleanup(func() { adminExec(t, dsn, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	if withSchema {
		adminExec(t, u.String(), ensureRolesSQL, "create schema integrations")
	}
	return u.String()
}

func adminExec(t *testing.T, dsn string, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	for _, sql := range stmts {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

func TestTheServiceComesUpOnAMigratedDatabaseAndEveryPartIsBuilt(t *testing.T) {
	s := newTestService(t, Deps{DSN: scratchDSN(t, true)})
	if !s.prepare(context.Background()) {
		state, reason := s.State()
		t.Fatalf("prepare did not report ready: state %d, %s", state, reason)
	}
	t.Cleanup(func() { s.store.Close() })
	if state, _ := s.State(); state != Ready {
		t.Errorf("state = %d", state)
	}
	if s.Connections() == nil || s.pacer == nil || s.worker == nil || s.syncer == nil || s.scheduler == nil {
		t.Errorf("a part was not built: manager=%v pacer=%v worker=%v syncer=%v", s.manager, s.pacer, s.worker, s.syncer)
	}

	// One pass of each ticker runs against the empty tables without failing.
	ctx := context.Background()
	logger, hook := logtest.NewNullLogger()
	s.log.Logger = logger
	s.eventTick(ctx)
	s.purgeTick(ctx)
	s.syncTick(ctx)
	s.renewTick(ctx)
	if n := len(hook.AllEntries()); n != 0 {
		t.Errorf("a pass over empty tables logged %d lines: %v", n, hook.AllEntries())
	}
	if known, err := s.Has(ctx, "acme", "t1"); err != nil || known {
		t.Errorf("a tenant with no connection is known: %v, %v", known, err)
	}
	if code, body, _ := call(t, s, http.MethodPost, "/integrations/v1/events/replay", true); code != http.StatusBadRequest || body.Code != "invalid_request" {
		t.Errorf("replay on an open store = %d %+v", code, body)
	}
}

func TestRunBringsTheServiceUpServesAndClosesTheStoreWhenTheContextEnds(t *testing.T) {
	s := newTestService(t, Deps{
		DSN: scratchDSN(t, true), EventEvery: 5 * time.Millisecond, SyncEvery: 5 * time.Millisecond,
		RenewEvery: 5 * time.Millisecond, PurgeEvery: 5 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	deadline := time.After(20 * time.Second)
	for {
		if state, _ := s.State(); state == Ready {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the service never came up")
		case <-time.After(10 * time.Millisecond):
		}
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-deadline:
		t.Fatal("Run did not return after its context ended")
	}
}

func TestADatabaseThatCannotBeOpenedTurnsTheFeatureOffUntilItClears(t *testing.T) {
	s := newTestService(t, Deps{DSN: "postgres://nobody@127.0.0.1:1/none?connect_timeout=2"})
	if s.prepare(context.Background()) {
		t.Fatal("prepare reported ready")
	}
	state, reason := s.State()
	if state != Unavailable || !strings.Contains(reason, "cannot open the database") || !s.recoverable {
		t.Errorf("state %d, reason %q, recoverable %v", state, reason, s.recoverable)
	}
}

func TestADatabaseWithoutTheSchemaSaysSoAndIsRetriedLater(t *testing.T) {
	s := newTestService(t, Deps{DSN: scratchDSN(t, false)})
	logger, hook := logtest.NewNullLogger()
	s.log.Logger = logger
	if s.prepare(context.Background()) {
		t.Fatal("prepare reported ready")
	}
	state, reason := s.State()
	if state != Unavailable || !strings.Contains(reason, `schema "integrations" does not exist`) || !s.recoverable {
		t.Errorf("state %d, reason %q, recoverable %v", state, reason, s.recoverable)
	}
	if n := len(hook.AllEntries()); n != 1 {
		t.Errorf("logged %d lines, want the one failure", n)
	}
}

func TestAMigrationFailureThatIsNotAMissingSchemaIsReportedAsAFailedMigration(t *testing.T) {
	s := newTestService(t, Deps{})
	s.disableForMigration(errors.New("syntax error"))
	state, reason := s.State()
	if state != Unavailable || reason != "migration failed: syntax error" || !s.recoverable {
		t.Errorf("state %d, reason %q, recoverable %v", state, reason, s.recoverable)
	}
}

func TestAMissingSchemaIsNamedInTheReasonAndLoggedOncePerWindow(t *testing.T) {
	s := newTestService(t, Deps{})
	logger, hook := logtest.NewNullLogger()
	s.log.Logger = logger
	err := fmt.Errorf("%w: %s", serverdb.ErrSchemaMissing, "integrations")
	s.disableForMigration(err)
	s.disableForMigration(err)
	if _, reason := s.State(); reason != serverdb.MissingSchemaMessage("integrations") {
		t.Errorf("reason = %q", reason)
	}
	if n := len(hook.AllEntries()); n != 1 {
		t.Errorf("logged %d lines, want 1: a missing schema is not logged on every attempt", n)
	}
}
