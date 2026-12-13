package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/supatype/server/internal/serverdb"
)

// scratchDSN creates a database of its own on SUPATYPE_TEST_DSN (a superuser) and returns its DSN, so
// no test here meets another test's tables or the migrated database's. It is dropped afterwards.
func scratchDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("SUPATYPE_TEST_DSN")
	if dsn == "" {
		t.Skip("set SUPATYPE_TEST_DSN (a superuser) to run the integrations store tests against Postgres")
	}
	name := fmt.Sprintf("st_integrations_%d", time.Now().UnixNano())
	adminExec(t, dsn, "CREATE DATABASE "+name)
	t.Cleanup(func() { adminExec(t, dsn, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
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

// scratchStore is a store on a scratch database that has the schema, as the image provides it, and
// is not migrated yet.
func scratchStore(t *testing.T) *Store {
	t.Helper()
	dsn := scratchDSN(t)
	adminExec(t, dsn, ensureRolesSQL, "create schema integrations")
	s, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// migratedStore is a scratchStore with every table created.
func migratedStore(t *testing.T) *Store {
	t.Helper()
	s := scratchStore(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return s
}

// closedStore is a migrated store whose pool is closed, so every statement fails.
func closedStore(t *testing.T) *Store {
	t.Helper()
	s := migratedStore(t)
	s.Close()
	return s
}

func sqlExec(t *testing.T, s *Store, sql string, args ...any) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestOpeningNeedsADSNAndAReachableDatabase(t *testing.T) {
	ctx := context.Background()
	if _, err := Open(ctx, ""); err == nil || !strings.Contains(err.Error(), "no database DSN") {
		t.Errorf("empty DSN: got %v", err)
	}
	if _, err := Open(ctx, "postgres://%zz"); err == nil || !strings.Contains(err.Error(), "open") {
		t.Errorf("unparseable DSN: got %v", err)
	}
	// Port 1 refuses at once, so the ping fails without waiting on a timeout.
	if _, err := Open(ctx, "postgres://nobody@127.0.0.1:1/none?connect_timeout=2"); err == nil || !strings.Contains(err.Error(), "ping") {
		t.Errorf("unreachable database: got %v", err)
	}
}

func TestClosingAStoreThatNeverOpenedIsSafe(t *testing.T) {
	var none *Store
	none.Close()
	(&Store{}).Close()
}

func TestMigratingCreatesTheTablesAndRunsAgainWithoutHarm(t *testing.T) {
	s := scratchStore(t)
	ctx := context.Background()
	if s.Pool() == nil {
		t.Fatal("the store has no pool")
	}
	for i := 0; i < 2; i++ {
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	var tables int
	q := `select count(*) from information_schema.tables where table_schema = 'integrations'
		and table_name in ('events', 'connections', 'sync_state', 'sweep_seen', 'schema_migrations')`
	if err := s.pool.QueryRow(ctx, q).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 5 {
		t.Errorf("%d tables, want 5", tables)
	}
}

func TestMigratingWithoutTheSchemaSaysTheSchemaIsMissing(t *testing.T) {
	s, err := Open(context.Background(), scratchDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(context.Background()); !serverdb.IsSchemaMissing(err) {
		t.Errorf("want the missing-schema failure, got %v", err)
	}
}
