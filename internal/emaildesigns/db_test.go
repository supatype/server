package emaildesigns

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/supatype/server/internal/proxy"
)

// scratchDB creates a database of its own on SUPATYPE_TEST_DSN (a superuser), without the email
// schema, and returns its DSN.
func scratchDB(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("SUPATYPE_TEST_DSN")
	if dsn == "" {
		t.Skip("set SUPATYPE_TEST_DSN (a superuser) to run the email design tests against Postgres")
	}
	name := fmt.Sprintf("st_emails_%d", time.Now().UnixNano())
	execOn(t, dsn, "CREATE DATABASE "+name)
	t.Cleanup(func() { execOn(t, dsn, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	execOn(t, u.String(), `do $$ declare r text; begin foreach r in array array['anon','authenticated','service_role'] loop
		if not exists (select 1 from pg_roles where rolname = r) then execute format('create role %I nologin', r); end if;
	end loop; end $$`)
	return u.String()
}

// emailDB is a scratch database with the schema the engine would have made.
func emailDB(t *testing.T) string {
	t.Helper()
	dsn := scratchDB(t)
	execOn(t, dsn, "create schema email")
	return dsn
}

func execOn(t *testing.T, dsn, sql string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func declaring(names ...string) *proxy.RouteManifest {
	entries := map[string]proxy.ModelEmail{}
	for _, name := range names {
		entries[name] = proxy.ModelEmail{
			Model: "Booking", Events: []string{"create"}, To: proxy.EmailTo{Column: "email"},
			Details: map[string]string{"name": "name", "date": "starts_on"},
		}
	}
	if len(entries) == 0 {
		return &proxy.RouteManifest{}
	}
	return &proxy.RouteManifest{Emails: proxy.Emails{"bookings": entries}}
}

func design(subject string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"subject":%q,"settings":{"width":600},"blocks":[{"type":"text","data":{"body":"Hi {{name}}"}}]}`, subject))
}

func subjectOf(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var d struct{ Subject string }
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("design %s: %v", raw, err)
	}
	return d.Subject
}

// grantedLogin creates a login with no rights of its own, and returns its name and its DSN on dsn's
// database. The engine grants the server's login USAGE and CREATE on the schema, and nothing else.
func grantedLogin(t *testing.T, dsn string) (string, string) {
	t.Helper()
	login := fmt.Sprintf("st_email_server_%d", time.Now().UnixNano())
	admin := os.Getenv("SUPATYPE_TEST_DSN")
	execOn(t, admin, "create role "+login+" login password 'pw'")
	t.Cleanup(func() {
		execOn(t, dsn, "drop owned by "+login)
		execOn(t, admin, "drop role "+login)
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(login, "pw")
	return login, u.String()
}
