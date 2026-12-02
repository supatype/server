package txwrite

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests need a real Postgres from the supatype image, and run only in Docker, never against a
// Postgres on the host:
//
//	docker network create p3tx-net
//	docker run -d --name p3tx-pg --network p3tx-net -e POSTGRES_PASSWORD=pw supatype/postgres:17.2.18
//	# the data pool's login: a member of authenticated and of nothing else (review M1)
//	psql postgres://supatype_admin:pw@p3tx-pg:5432/postgres \n//	  -c "create role supatype_mcp_data login noinherit password 'pw'" \n//	  -c "grant authenticated to supatype_mcp_data with set true, inherit false"
//	SUPATYPE_LIVE_TXWRITE_ADMIN_DSN=postgres://supatype_admin:pw@p3tx-pg:5432/postgres \
//	SUPATYPE_LIVE_TXWRITE_DATA_DSN=postgres://supatype_mcp_data:pw@p3tx-pg:5432/postgres \
//	  go test ./internal/txwrite -run Live
//
// T8 also needs PostgREST on the same network and SUPATYPE_LIVE_TXWRITE_POSTGREST=http://p3tx-pr:3000.
//
// Skipped without the variables, so it never turns CI red for an absent dependency.
const (
	envAdmin     = "SUPATYPE_LIVE_TXWRITE_ADMIN_DSN"
	envData      = "SUPATYPE_LIVE_TXWRITE_DATA_DSN"
	envPostgREST = "SUPATYPE_LIVE_TXWRITE_POSTGREST"
	jwtSecret    = "p3tx-secret-p3tx-secret-p3tx-secret-0123456789"
)

// live is one test's database: a private schema, the admin pool that builds it and the data DSN the
// path under test logs in with.
type live struct {
	t       *testing.T
	admin   *pgxpool.Pool
	dataDSN string
	adminDS string
	schema  string
}

var schemaSeq atomic.Int64

func newLive(t *testing.T) *live {
	t.Helper()
	adminDSN, dataDSN := os.Getenv(envAdmin), os.Getenv(envData)
	if adminDSN == "" || dataDSN == "" {
		t.Skip("set " + envAdmin + " and " + envData + " to run against the supatype Postgres image")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	l := &live{t: t, admin: admin, dataDSN: dataDSN, adminDS: adminDSN,
		schema: fmt.Sprintf("txw_%d_%d", time.Now().UnixNano()%1_000_000, schemaSeq.Add(1))}
	l.exec(`create schema if not exists auth`,
		`create or replace function auth.uid() returns uuid language sql stable as
		   $$ select nullif(nullif(current_setting('request.jwt.claims', true), '')::jsonb ->> 'sub', '')::uuid $$`,
		`grant usage on schema auth to anon, authenticated, service_role`,
		`grant execute on function auth.uid() to anon, authenticated, service_role`,
		`create schema if not exists supatype_mcp`,
		`grant usage on schema supatype_mcp to authenticated`,
		`create schema `+l.schema,
		`grant usage on schema `+l.schema+` to authenticated`)
	t.Cleanup(func() {
		l.exec(`drop schema if exists ` + l.schema + ` cascade`)
	})
	return l
}

// sub is l as seen by a subtest, so a failure ends the subtest and not the test around it.
func (l *live) sub(t *testing.T) *live {
	c := *l
	c.t = t
	return &c
}

func (l *live) exec(stmts ...string) {
	l.t.Helper()
	for _, s := range stmts {
		if _, err := l.admin.Exec(context.Background(), s); err != nil {
			l.t.Fatalf("setup %q: %v", s, err)
		}
	}
}

// tool creates supatype_mcp.<name>, a STABLE SQL function returning setof jsonb, and grants it.
func (l *live) tool(name, args, body string) pgx.Identifier {
	l.t.Helper()
	fn := l.schema + "_" + name
	l.exec(fmt.Sprintf(`create or replace function supatype_mcp.%s(%s) returns setof jsonb
		language sql stable security invoker set search_path = '' as $$ %s $$`, fn, args, body),
		fmt.Sprintf(`grant execute on function supatype_mcp.%s(%s) to authenticated`, fn, args))
	l.t.Cleanup(func() { l.exec(fmt.Sprintf(`drop function if exists supatype_mcp.%s(%s)`, fn, args)) })
	return pgx.Identifier{"supatype_mcp", fn}
}

// plpgsqlTool is tool with a plpgsql body.
func (l *live) plpgsqlTool(name, args, body string) pgx.Identifier {
	l.t.Helper()
	fn := l.schema + "_" + name
	l.exec(fmt.Sprintf(`create or replace function supatype_mcp.%s(%s) returns setof jsonb
		language plpgsql stable security invoker set search_path = '' as $$ %s $$`, fn, args, body),
		fmt.Sprintf(`grant execute on function supatype_mcp.%s(%s) to authenticated`, fn, args))
	l.t.Cleanup(func() { l.exec(fmt.Sprintf(`drop function if exists supatype_mcp.%s(%s)`, fn, args)) })
	return pgx.Identifier{"supatype_mcp", fn}
}

// pool opens a data pool of n connections through OpenPool, as the gateway does.
func (l *live) pool(n int32, dsn ...string) *pgxpool.Pool {
	l.t.Helper()
	d := l.dataDSN
	if len(dsn) > 0 {
		d = dsn[0]
	}
	p, err := OpenPool(context.Background(), d, n)
	if err != nil {
		l.t.Fatalf("OpenPool: %v", err)
	}
	l.t.Cleanup(p.Close)
	return p
}

func (l *live) executor(p Pool, mut ...func(*Config)) *Executor {
	cfg := Config{Pool: p}
	for _, m := range mut {
		m(&cfg)
	}
	return New(cfg)
}

func (l *live) identity(sub string) Identity {
	return Identity{
		Claims:    map[string]any{"role": AppRole, "sub": sub, "aud": "authenticated"},
		ClientID:  "client-1",
		RequestID: "req-1",
		Schema:    l.schema,
	}
}

// dsnAs is the data DSN with another login.
func dsnAs(t *testing.T, base, user, password string) string {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(user, password)
	return u.String()
}

func (l *live) scalar(sql string, args ...any) string {
	l.t.Helper()
	var out *string
	if err := l.admin.QueryRow(context.Background(), sql, args...).Scan(&out); err != nil {
		l.t.Fatalf("%s: %v", sql, err)
	}
	if out == nil {
		return "<null>"
	}
	return strings.TrimSpace(*out)
}

const (
	alice = "00000000-0000-0000-0000-00000000000a"
	bob   = "00000000-0000-0000-0000-00000000000b"
)
