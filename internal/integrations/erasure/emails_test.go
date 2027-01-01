package erasure

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/supatype/server/internal/integrations/spec"
)

func TestAnEraseThatCannotDeleteItsEmailsErasesNothing(t *testing.T) {
	down := errors.New("the email table is locked")
	db := tenantDB()
	db.script.emails = true
	db.script.exec = func(s stmt) (int64, error) {
		if strings.Contains(s.sql, sentEmails) {
			return 0, down
		}
		return 1, nil
	}
	e, _ := newTestEraser(db, tenantRules())
	if _, err := e.Tenant(context.Background(), tenantValue, ""); !errors.Is(err, down) {
		t.Fatalf("Tenant = %v, want the failure to delete the emails", err)
	}
	if writes := db.writes(); len(writes) != 1 || !strings.Contains(writes[0].sql, sentEmails) {
		t.Errorf("writes = %+v, want the emails tried first and no record touched after", writes)
	}
}

// emailsDB is a real database with two people's bookings and the emails about them.
func emailsDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, admin := context.Background(), os.Getenv("SUPATYPE_TEST_DSN")
	if admin == "" {
		t.Skip("set SUPATYPE_TEST_DSN (a superuser) to run this against Postgres")
	}
	run := func(dsn, sql string) {
		t.Helper()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close(ctx) }()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	name := fmt.Sprintf("st_erasure_%d", time.Now().UnixNano())
	run(admin, "create database "+name)
	t.Cleanup(func() { run(admin, "drop database if exists "+name+" with (force)") })
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	run(u.String(), `create schema email;
		create table email.deliveries (id text primary key, table_name text not null, record jsonb not null);
		create table public.bookings (id bigint primary key, shop text, customer text, email text);
		insert into public.bookings values (1, 'a', 'ada', 'ada@mail.test'), (2, 'a', 'bob', 'bob@mail.test'), (3, 'b', 'ada', 'ada@mail.test');
		create table public.visits (at timestamp, shop text, customer text, email text, primary key (shop, at));
		insert into public.visits values ('2027-01-01 09:00', 'a', 'cal', 'cal@mail.test'), ('2027-01-02 09:00', 'a', 'dee', 'dee@mail.test');
		insert into email.deliveries values ('ada in a', 'bookings', '{"id":1}'), ('bob in a', 'bookings', '{"id":2}'),
			('ada in b', 'bookings', '{"id":3}'), ('another table', 'orders', '{"id":1}'), ('no key', 'bookings', '{}'),
			('cal', 'visits', '{"at":"2027-01-01 09:00:00","shop":"a"}'), ('dee', 'visits', '{"at":"2027-01-02 09:00:00","shop":"a"}')`)
	pool, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestErasingARecordDeletesTheEmailsAboutItAndNoOthers(t *testing.T) {
	rule := spec.Erasure{Tenant: "shop", Subject: "customer", SubjectFallback: "email", Personal: []string{"email"}}
	rules := map[string]spec.Erasure{"bookings": rule, "visits": rule}
	for name, c := range map[string]struct {
		erase func(*Eraser) error
		left  []string
	}{
		"one person in one shop": {
			func(e *Eraser) error { _, err := e.Subject(context.Background(), "a", "ada"); return err },
			[]string{"ada in b", "another table", "bob in a", "cal", "dee", "no key"},
		},
		"one address in one shop": {
			func(e *Eraser) error {
				_, err := e.SubjectFallback(context.Background(), "a", "bob@mail.test")
				return err
			},
			[]string{"ada in a", "ada in b", "another table", "cal", "dee", "no key"},
		},
		"a record found by a time and a shop": {
			func(e *Eraser) error { _, err := e.Subject(context.Background(), "a", "cal"); return err },
			[]string{"ada in a", "ada in b", "another table", "bob in a", "dee", "no key"},
		},
		"a whole shop": {
			func(e *Eraser) error { _, err := e.Tenant(context.Background(), "a", ""); return err },
			[]string{"ada in b", "another table", "no key"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool := emailsDB(t)
			if err := c.erase(New(pool, func() *spec.Set { return &spec.Set{Erasure: rules} }, "public")); err != nil {
				t.Fatal(err)
			}
			rows, err := pool.Query(context.Background(), "select id from email.deliveries order by id collate \"C\"")
			if err != nil {
				t.Fatal(err)
			}
			left, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil || !reflect.DeepEqual(left, c.left) {
				t.Errorf("emails left = %v, %v, want %v", left, err, c.left)
			}
		})
	}
}
