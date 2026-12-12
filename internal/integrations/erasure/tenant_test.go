package erasure

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
)

// tenantDB answers the foreign key read with orders -> customers, and every delete with a count.
func tenantDB() *fakeDB {
	return &fakeDB{script: script{
		query: func(s stmt) ([][]any, error) {
			if strings.Contains(s.sql, "pg_constraint") {
				return [][]any{{"orders", "customers"}}, nil
			}
			return nil, nil
		},
		exec: func(s stmt) (int64, error) {
			switch {
			case strings.Contains(s.sql, `"customers"`):
				return 2, nil
			case strings.Contains(s.sql, `"orders"`):
				return 7, nil
			case strings.Contains(s.sql, `"events"`):
				return 4, nil
			case strings.Contains(s.sql, `"connections"`):
				return 1, nil
			}
			return 0, nil
		},
	}}
}

func tenantRules() map[string]spec.Erasure {
	return map[string]spec.Erasure{
		"customers": {Tenant: "account_ref", Subject: "customer_id", Personal: []string{"email"}},
		"orders":    {Tenant: "account_ref"},
		"audit":     {Subject: "actor", Personal: []string{"note"}},
	}
}

func TestTenantDeletesChildrenBeforeParents(t *testing.T) {
	db := tenantDB()
	e, _ := newTestEraser(db, tenantRules())
	rep, err := e.Tenant(context.Background(), tenantValue, "")
	if err != nil {
		t.Fatalf("Tenant: %v", err)
	}
	want := []TableCount{{Table: "orders", Rows: 7}, {Table: "customers", Rows: 2}}
	if !reflect.DeepEqual(rep.Tables, want) {
		t.Errorf("tables = %+v, want %+v (orders reference customers, so orders go first)", rep.Tables, want)
	}
	writes := db.writes()
	if len(writes) != 2 || writes[0].sql != `DELETE FROM "workspace"."orders" WHERE "account_ref" = $1` ||
		writes[1].sql != `DELETE FROM "workspace"."customers" WHERE "account_ref" = $1` ||
		!reflect.DeepEqual(writes[0].args, []any{tenantValue}) {
		t.Errorf("writes = %+v", writes)
	}
	if rep.Events != 0 || rep.Connection {
		t.Errorf("events=%d connection=%v without an integration, want none", rep.Events, rep.Connection)
	}
	for i, tx := range db.txs {
		if i > 0 && !tx.committed {
			t.Errorf("transaction %d not committed", i)
		}
	}
}

func TestTenantReadsTheForeignKeysOfOnlyTheTablesItErases(t *testing.T) {
	db := tenantDB()
	e, _ := newTestEraser(db, tenantRules())
	if _, err := e.Tenant(context.Background(), tenantValue, ""); err != nil {
		t.Fatalf("Tenant: %v", err)
	}
	for _, s := range db.statements() {
		if strings.Contains(s.sql, "pg_constraint") {
			if !reflect.DeepEqual(s.args, []any{"workspace", []string{"customers", "orders"}}) {
				t.Errorf("foreign key read args = %v", s.args)
			}
			return
		}
	}
	t.Error("the foreign keys were not read at call time")
}

func TestTenantWithOneTableNeedsNoForeignKeyRead(t *testing.T) {
	db := tenantDB()
	e, _ := newTestEraser(db, map[string]spec.Erasure{"workspaces": {Tenant: "domain"}})
	rep, err := e.Tenant(context.Background(), tenantValue, "")
	if err != nil || len(rep.Tables) != 1 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	for _, s := range db.statements() {
		if strings.Contains(s.sql, "pg_constraint") {
			t.Error("read foreign keys for a single table")
		}
	}
}

func TestTenantWithAnIntegrationAlsoDeletesEventsSyncStateAndTheConnection(t *testing.T) {
	db := tenantDB()
	e, _ := newTestEraser(db, tenantRules())
	rep, err := e.Tenant(context.Background(), tenantValue, "acme")
	if err != nil {
		t.Fatalf("Tenant: %v", err)
	}
	if rep.Events != 4 || !rep.Connection {
		t.Errorf("events=%d connection=%v, want 4 and true", rep.Events, rep.Connection)
	}
	var tables []string
	for _, w := range db.writes()[2:] {
		tables = append(tables, w.sql[:strings.Index(w.sql, " WHERE")])
		if !reflect.DeepEqual(w.args, []any{"acme", tenantValue}) {
			t.Errorf("args of %q = %v, want the integration then the tenant", w.sql, w.args)
		}
	}
	want := []string{
		`DELETE FROM "integrations"."events"`,
		`DELETE FROM "integrations"."sweep_seen"`,
		`DELETE FROM "integrations"."sync_state"`,
		`DELETE FROM "integrations"."connections"`,
	}
	if !reflect.DeepEqual(tables, want) {
		t.Errorf("integration deletes = %q, want %q", tables, want)
	}
	last := db.txs[len(db.txs)-1]
	if !last.committed {
		t.Error("the integration rows were not committed")
	}
}

func TestTenantSkipsIntegrationTablesThatDoNotExistYet(t *testing.T) {
	db := tenantDB()
	db.script.queryRow = func(stmt) ([]any, error) { return []any{false}, nil }
	e, _ := newTestEraser(db, tenantRules())
	rep, err := e.Tenant(context.Background(), tenantValue, "acme")
	if err != nil {
		t.Fatalf("Tenant: %v", err)
	}
	if rep.Events != 0 || rep.Connection || len(db.writes()) != 2 {
		t.Errorf("events=%d connection=%v writes=%d, want nothing beyond the two model tables", rep.Events, rep.Connection, len(db.writes()))
	}
}

func TestTenantReportsAFailureOfTheIntegrationRows(t *testing.T) {
	db := tenantDB()
	db.script.queryRow = func(stmt) ([]any, error) { return nil, errors.New("relation lookup failed") }
	e, _ := newTestEraser(db, tenantRules())
	if _, err := e.Tenant(context.Background(), tenantValue, "acme"); err == nil || !strings.Contains(err.Error(), "integration rows") {
		t.Errorf("err = %v", err)
	}
	db = tenantDB()
	inner := db.script.exec
	db.script.exec = func(s stmt) (int64, error) {
		if strings.Contains(s.sql, `"integrations"`) {
			return 0, errors.New("disk full")
		}
		return inner(s)
	}
	e, _ = newTestEraser(db, tenantRules())
	if _, err := e.Tenant(context.Background(), tenantValue, "acme"); err == nil || !strings.Contains(err.Error(), "integration rows") {
		t.Errorf("err = %v", err)
	}
}

func TestTenantFailsOnAnEmptyTenantAndOnATableError(t *testing.T) {
	e, _ := newTestEraser(tenantDB(), tenantRules())
	if _, err := e.Tenant(context.Background(), "", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty tenant: err = %v, want ErrInvalid", err)
	}
	db := tenantDB()
	db.script.exec = func(stmt) (int64, error) { return 0, errors.New("foreign key violation") }
	e, _ = newTestEraser(db, tenantRules())
	rep, err := e.Tenant(context.Background(), tenantValue, "")
	if err == nil || !strings.Contains(err.Error(), "table orders") || len(rep.Tables) != 0 {
		t.Errorf("rep=%+v err=%v", rep, err)
	}
}

func TestTenantRefusesForeignKeysItCannotReadOrOrder(t *testing.T) {
	db := tenantDB()
	db.script.query = func(stmt) ([][]any, error) { return nil, errors.New("permission denied for pg_constraint") }
	e, _ := newTestEraser(db, tenantRules())
	if _, err := e.Tenant(context.Background(), tenantValue, ""); err == nil || !strings.Contains(err.Error(), "foreign keys") {
		t.Errorf("read failure: err = %v", err)
	}
	db = tenantDB()
	db.script.beginErr = errors.New("no connection")
	e, _ = newTestEraser(db, tenantRules())
	if _, err := e.Tenant(context.Background(), tenantValue, ""); err == nil || !strings.Contains(err.Error(), "foreign keys") {
		t.Errorf("begin failure: err = %v", err)
	}
	db = tenantDB()
	db.script.query = func(stmt) ([][]any, error) { return [][]any{{"orders", "customers"}, {"customers", "orders"}}, nil }
	e, _ = newTestEraser(db, tenantRules())
	_, err := e.Tenant(context.Background(), tenantValue, "")
	if err == nil || !strings.Contains(err.Error(), "cycle") || len(db.writes()) != 0 {
		t.Errorf("cycle: err=%v writes=%d", err, len(db.writes()))
	}
}

func TestOrderChildrenFirst(t *testing.T) {
	cases := map[string]struct {
		tables []string
		edges  []edge
		want   []string
	}{
		"no keys keeps name order": {[]string{"b", "a", "c"}, nil, []string{"a", "b", "c"}},
		"a chain":                  {[]string{"a", "b", "c"}, []edge{{"c", "b"}, {"b", "a"}}, []string{"c", "b", "a"}},
		"two children, one parent": {[]string{"p", "x", "y"}, []edge{{"y", "p"}, {"x", "p"}}, []string{"x", "y", "p"}},
		"a key to a table outside": {[]string{"a", "b"}, []edge{{"a", "zzz"}, {"zzz", "b"}}, []string{"a", "b"}},
		"a self reference":         {[]string{"a"}, []edge{{"a", "a"}}, []string{"a"}},
		"the same key twice":       {[]string{"a", "b"}, []edge{{"b", "a"}, {"b", "a"}}, []string{"b", "a"}},
	}
	for name, c := range cases {
		got, err := orderChildrenFirst(c.tables, c.edges)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v (%v), want %v", name, got, err, c.want)
		}
	}
}

func TestOrderChildrenFirstNamesTheTablesOfACycle(t *testing.T) {
	_, err := orderChildrenFirst([]string{"a", "b", "c"}, []edge{{"a", "b"}, {"b", "a"}})
	if err == nil || !strings.HasSuffix(err.Error(), ": a, b") {
		t.Errorf("err = %v, want the cycle a, b without c", err)
	}
}
