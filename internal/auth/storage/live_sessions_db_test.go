package storage

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	liveSessionID    = "11111111-1111-4111-8111-111111111111"
	expiredSessionID = "22222222-2222-4222-8222-222222222222"
	limitedSessionID = "33333333-3333-4333-8333-333333333333"
	unknownSessionID = "44444444-4444-4444-8444-444444444444"
	bannedSessionID  = "55555555-5555-4555-8555-555555555555"
	unbannedID       = "66666666-6666-4666-8666-666666666666"
	orphanSessionID  = "77777777-7777-4777-8777-777777777777"
	removedSessionID = "88888888-8888-4888-8888-888888888888"
)

// liveSessionsUsers is one user per state that decides a session, and a session for each. The
// orphan's user row is gone, which the real table's foreign key would not leave behind.
const liveSessionsUsers = `
	CREATE TABLE auth.users (id uuid PRIMARY KEY, banned_until timestamptz, deleted_at timestamptz);
	ALTER TABLE auth.users ENABLE ROW LEVEL SECURITY;
	CREATE TABLE auth.sessions (id uuid PRIMARY KEY, user_id uuid NOT NULL, not_after timestamptz);
	ALTER TABLE auth.sessions ENABLE ROW LEVEL SECURITY;
	INSERT INTO auth.users VALUES
	  ('aaaaaaaa-0000-4000-8000-000000000001', NULL, NULL),
	  ('aaaaaaaa-0000-4000-8000-000000000002', now() + interval '1 hour', NULL),
	  ('aaaaaaaa-0000-4000-8000-000000000003', now() - interval '1 minute', NULL),
	  ('aaaaaaaa-0000-4000-8000-000000000004', NULL, now());`

// liveSessionsFixture is a database laid out as the Supatype image leaves it: schema auth belongs
// to another role than the migrator, and the migrator's default privileges hand new functions out.
type liveSessionsFixture struct {
	dsn      string
	migrator string
	other    string
	conn     *pgx.Conn
}

func newLiveSessionsFixture(t *testing.T) liveSessionsFixture {
	t.Helper()
	suffix := time.Now().UnixNano()
	f := liveSessionsFixture{migrator: fmt.Sprintf("st_migrator_%d", suffix), other: fmt.Sprintf("st_other_%d", suffix)}
	// Registered before the database is made, so it runs after the database is dropped.
	t.Cleanup(func() {
		adminExec(t, os.Getenv("SUPATYPE_TEST_DSN"), fmt.Sprintf("DROP ROLE %s, %s", f.migrator, f.other))
	})
	dsn := scratchDatabase(t)
	f.dsn = dsn
	adminExec(t, dsn, `DO $$ BEGIN CREATE ROLE supatype_realtime_admin; EXCEPTION WHEN duplicate_object THEN NULL; END $$`)
	adminExec(t, dsn, fmt.Sprintf(`
		CREATE ROLE %[1]s; CREATE ROLE %[2]s;
		CREATE SCHEMA auth;
		GRANT USAGE, CREATE ON SCHEMA auth TO %[1]s;
		GRANT USAGE ON SCHEMA auth TO supatype_realtime_admin;
		SET ROLE %[1]s;
		%[6]s
		INSERT INTO auth.sessions (id, user_id, not_after) VALUES
		  ('%[3]s', 'aaaaaaaa-0000-4000-8000-000000000001', NULL),
		  ('%[4]s', 'aaaaaaaa-0000-4000-8000-000000000001', now() - interval '1 minute'),
		  ('%[5]s', 'aaaaaaaa-0000-4000-8000-000000000001', now() + interval '1 hour'),
		  ('%[7]s', 'aaaaaaaa-0000-4000-8000-000000000002', NULL),
		  ('%[8]s', 'aaaaaaaa-0000-4000-8000-000000000003', NULL),
		  ('%[9]s', 'aaaaaaaa-0000-4000-8000-00000000000f', NULL),
		  ('%[10]s', 'aaaaaaaa-0000-4000-8000-000000000004', NULL);
		ALTER DEFAULT PRIVILEGES IN SCHEMA auth GRANT ALL ON ROUTINES TO %[2]s;`,
		f.migrator, f.other, liveSessionID, expiredSessionID, limitedSessionID,
		liveSessionsUsers, bannedSessionID, unbannedID, orphanSessionID, removedSessionID))

	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	f.conn = conn
	f.migrate(t)
	return f
}

// migrate runs the migration file as the migrator, as `supatype-server migrate` would.
func (f liveSessionsFixture) migrate(t *testing.T) {
	t.Helper()
	tmpl, err := template.ParseFiles("../../../migrations/20261229180000_add_live_sessions.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	var sql strings.Builder
	if err := tmpl.Execute(&sql, map[string]any{"Options": map[string]string{"Namespace": "auth"}}); err != nil {
		t.Fatal(err)
	}
	adminExec(t, f.dsn, fmt.Sprintf("SET ROLE %s; %s", f.migrator, sql.String()))
}

// liveAs asks about every session as role.
func (f liveSessionsFixture) liveAs(t *testing.T, role string) ([]string, error) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.conn.Exec(ctx, "SET ROLE "+role); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = f.conn.Exec(ctx, "RESET ROLE") }()
	ids := []string{liveSessionID, expiredSessionID, limitedSessionID, unknownSessionID,
		bannedSessionID, unbannedID, orphanSessionID, removedSessionID}
	rows, err := f.conn.Query(ctx, "SELECT id::text FROM auth.live_sessions($1::uuid[]) AS id ORDER BY 1", ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func wantDenied(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "42501") {
		t.Errorf("%s: err = %v, want permission denied (42501)", what, err)
	}
}

func TestLiveSessionsAnswersRealtimeOnly(t *testing.T) {
	f := newLiveSessionsFixture(t)

	got, err := f.liveAs(t, "supatype_realtime_admin")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{liveSessionID, limitedSessionID, unbannedID}; !slices.Equal(got, want) {
		t.Errorf("live sessions = %v, want %v", got, want)
	}

	_, err = f.liveAs(t, f.other)
	wantDenied(t, err, "a role that default privileges gave EXECUTE")

	for _, table := range []string{"auth.sessions", "auth.users"} {
		_, err = f.conn.Exec(context.Background(), "SET ROLE supatype_realtime_admin; SELECT 1 FROM "+table)
		wantDenied(t, err, "realtime reading "+table)
	}
}

func TestLiveSessionsFollowsABanAndItsEnd(t *testing.T) {
	f := newLiveSessionsFixture(t)
	for _, step := range []struct {
		until string
		live  bool
	}{{"now() + interval '1 hour'", false}, {"now() - interval '1 second'", true}, {"NULL", true}} {
		adminExec(t, f.dsn, "UPDATE auth.users SET banned_until = "+step.until+
			" WHERE id = 'aaaaaaaa-0000-4000-8000-000000000001'")
		got, err := f.liveAs(t, "supatype_realtime_admin")
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(got, liveSessionID) != step.live {
			t.Errorf("banned_until = %s: session live = %v, want %v", step.until, !step.live, step.live)
		}
	}
}

func TestGrantLiveSessionsReachesALoginMadeAfterTheMigration(t *testing.T) {
	f := newLiveSessionsFixture(t)
	adminExec(t, f.dsn, "REVOKE ALL ON FUNCTION auth.live_sessions(uuid[]) FROM supatype_realtime_admin")
	_, err := f.liveAs(t, "supatype_realtime_admin")
	wantDenied(t, err, "before the grant")

	db := migrationConn(t, f.dsn, "auth")
	if err := GrantLiveSessions(db, "auth"); err != nil {
		t.Fatal(err)
	}

	if _, err := f.liveAs(t, "supatype_realtime_admin"); err != nil {
		t.Errorf("after GrantLiveSessions: %v", err)
	}
}

func TestGrantLiveSessionsDoesNothingWithoutTheFunction(t *testing.T) {
	db := migrationConn(t, scratchDatabase(t), "auth")
	if err := GrantLiveSessions(db, "auth"); err != nil {
		t.Errorf("GrantLiveSessions on a database without the function: %v", err)
	}
}
