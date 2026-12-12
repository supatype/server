package erasure

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
)

const subjectValue = "subject-value-9f3a"
const tenantValue = "tenant-value-77c1"

// accountRules is a manifest with the four shapes of entry: tenant and subject, subject only,
// a subject with nothing personal, and a tenant with no subject.
func accountRules() map[string]spec.Erasure {
	return map[string]spec.Erasure{
		"customers":  {Tenant: "account_ref", Subject: "customer_id", Personal: []string{"email", "phone"}},
		"orders":     {Subject: "customer_id", Personal: []string{"note"}},
		"audit":      {Subject: "actor"},
		"workspaces": {Tenant: "domain"},
	}
}

func accountColumns(s stmt) [][]any {
	switch s.args[1] {
	case "customers":
		return columnsFor(map[string]column{
			"email": {nullable: true, dataType: "text"},
			"phone": {nullable: false, dataType: "text"},
		})
	case "orders":
		return columnsFor(map[string]column{"note": {nullable: true, dataType: "text"}})
	}
	return nil
}

func countByTable(s stmt) int64 {
	switch {
	case strings.Contains(s.sql, `"customers"`):
		return 3
	case strings.Contains(s.sql, `"orders"`):
		return 5
	}
	return 0
}

func subjectDB() *fakeDB {
	return &fakeDB{script: script{
		query: func(s stmt) ([][]any, error) { return accountColumns(s), nil },
		exec:  func(s stmt) (int64, error) { return countByTable(s), nil },
	}}
}

func TestSubjectBlanksEachModelInItsOwnTransaction(t *testing.T) {
	db := subjectDB()
	e, _ := newTestEraser(db, accountRules())
	rep, err := e.Subject(context.Background(), tenantValue, subjectValue)
	if err != nil {
		t.Fatalf("Subject: %v", err)
	}
	want := []TableCount{{Table: "customers", Rows: 3}, {Table: "orders", Rows: 5}}
	if !reflect.DeepEqual(rep.Tables, want) {
		t.Errorf("tables = %+v, want %+v", rep.Tables, want)
	}
	if len(db.txs) != 2 {
		t.Fatalf("transactions = %d, want one per model (2)", len(db.txs))
	}
	for i, tx := range db.txs {
		if !tx.committed || tx.rolledBack {
			t.Errorf("transaction %d committed=%v rolledBack=%v", i, tx.committed, tx.rolledBack)
		}
	}
}

func TestSubjectUpdatesOnlyTheNamedColumnsOfTheSubjectAndTenant(t *testing.T) {
	db := subjectDB()
	e, _ := newTestEraser(db, accountRules())
	if _, err := e.Subject(context.Background(), tenantValue, subjectValue); err != nil {
		t.Fatalf("Subject: %v", err)
	}
	writes := db.writes()
	if len(writes) != 2 {
		t.Fatalf("writes = %d, want 2 (a table with nothing personal, or with no subject, is left alone): %+v", len(writes), writes)
	}
	wantCustomers := `UPDATE "workspace"."customers" SET "email" = NULL, "phone" = '' ` +
		`WHERE "customer_id"::text = $1 AND "account_ref" = $2 AND ("email" IS NOT NULL OR "phone" <> '')`
	if writes[0].sql != wantCustomers || !reflect.DeepEqual(writes[0].args, []any{subjectValue, tenantValue}) {
		t.Errorf("customers write = %q %v", writes[0].sql, writes[0].args)
	}
	wantOrders := `UPDATE "workspace"."orders" SET "note" = NULL WHERE "customer_id"::text = $1 AND ("note" IS NOT NULL)`
	if writes[1].sql != wantOrders || !reflect.DeepEqual(writes[1].args, []any{subjectValue}) {
		t.Errorf("orders write = %q %v: a table with no tenant column must not be filtered by tenant", writes[1].sql, writes[1].args)
	}
}

func TestSubjectNeverLogsAValue(t *testing.T) {
	e, hook := newTestEraser(subjectDB(), accountRules())
	if _, err := e.Subject(context.Background(), tenantValue, subjectValue); err != nil {
		t.Fatalf("Subject: %v", err)
	}
	entries := hook.AllEntries()
	if len(entries) != 1 {
		t.Fatalf("log entries = %d, want 1", len(entries))
	}
	line := entries[0].Message
	for k, v := range entries[0].Data {
		line += " " + k + "=" + toString(v)
	}
	if strings.Contains(line, subjectValue) || strings.Contains(line, tenantValue) {
		t.Errorf("the log line carries a value: %s", line)
	}
	if entries[0].Data["rows"] != int64(8) || entries[0].Data["tables"] != "customers=3,orders=5" {
		t.Errorf("the log line lacks the counts: %v", entries[0].Data)
	}
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func TestSubjectRollsBackTheModelThatFailsAndKeepsTheOnesDone(t *testing.T) {
	db := subjectDB()
	db.script.exec = func(s stmt) (int64, error) {
		if strings.Contains(s.sql, `"orders"`) {
			return 0, errors.New("deadlock detected")
		}
		return 3, nil
	}
	e, _ := newTestEraser(db, accountRules())
	rep, err := e.Subject(context.Background(), tenantValue, subjectValue)
	if err == nil || !strings.Contains(err.Error(), "table orders") {
		t.Fatalf("err = %v, want one naming table orders", err)
	}
	if strings.Contains(err.Error(), subjectValue) {
		t.Errorf("the error carries the subject: %v", err)
	}
	if len(rep.Tables) != 1 || rep.Tables[0].Table != "customers" {
		t.Errorf("tables = %+v, want only the finished customers", rep.Tables)
	}
	if !db.txs[0].committed || db.txs[1].committed || !db.txs[1].rolledBack {
		t.Errorf("customers committed=%v; orders committed=%v rolledBack=%v", db.txs[0].committed, db.txs[1].committed, db.txs[1].rolledBack)
	}
}

func TestSubjectRefusesAColumnTheTableLacksBeforeWritingAnything(t *testing.T) {
	db := subjectDB()
	db.script.query = func(s stmt) ([][]any, error) {
		return columnsFor(map[string]column{"email": {nullable: true, dataType: "text"}}), nil
	}
	e, _ := newTestEraser(db, map[string]spec.Erasure{"customers": {Subject: "id", Personal: []string{"email", "phone"}}})
	_, err := e.Subject(context.Background(), "", subjectValue)
	if err == nil || !strings.Contains(err.Error(), `column "phone" does not exist`) {
		t.Fatalf("err = %v", err)
	}
	if len(db.writes()) != 0 || !db.txs[0].rolledBack {
		t.Errorf("writes=%d rolledBack=%v", len(db.writes()), db.txs[0].rolledBack)
	}
}

func TestSubjectFailsEarlyOnTheDatabaseAndTheArguments(t *testing.T) {
	e, _ := newTestEraser(subjectDB(), accountRules())
	if _, err := e.Subject(context.Background(), "t", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty subject: err = %v, want ErrInvalid", err)
	}
	nodb := New(nil, nil, "")
	if _, err := nodb.Subject(context.Background(), "t", "s"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("no database: err = %v, want ErrUnavailable", err)
	}
	if _, err := nodb.Tenant(context.Background(), "t", ""); !errors.Is(err, ErrUnavailable) {
		t.Errorf("no database (tenant): err = %v, want ErrUnavailable", err)
	}
}

func TestSubjectReportsTheTransactionStepsThatFail(t *testing.T) {
	for name, s := range map[string]script{
		"begin":   {beginErr: errors.New("no connection")},
		"columns": {query: func(stmt) ([][]any, error) { return nil, errors.New("permission denied") }},
		"commit":  {query: func(s stmt) ([][]any, error) { return accountColumns(s), nil }, commitErr: errors.New("connection lost")},
	} {
		e, _ := newTestEraser(&fakeDB{script: s}, accountRules())
		if _, err := e.Subject(context.Background(), "t", "s"); err == nil || !strings.Contains(err.Error(), "table customers") {
			t.Errorf("%s: err = %v, want one naming table customers", name, err)
		}
	}
}

func TestSubjectWithNoManifestDoesNothing(t *testing.T) {
	db := subjectDB()
	for _, e := range []*Eraser{New(db, nil, ""), New(db, func() *spec.Set { return nil }, "")} {
		rep, err := e.Subject(context.Background(), "t", "s")
		if err != nil || len(rep.Tables) != 0 || rep.Tables == nil || len(db.txs) != 0 {
			t.Errorf("rep=%+v err=%v txs=%d", rep, err, len(db.txs))
		}
	}
}

func TestBlankPlanChoosesTheBlankValueByType(t *testing.T) {
	cols := map[string]column{
		"a": {nullable: true, dataType: "integer"},
		"b": {dataType: "text"},
		"c": {dataType: "character varying"},
		"d": {dataType: "jsonb"},
		"e": {dataType: "json"},
		"f": {dataType: "ARRAY"},
		"g": {dataType: "character"},
	}
	sets, changed, err := blankPlan([]string{"a", "b", "c", "d", "e", "f", "g"}, cols)
	if err != nil {
		t.Fatalf("blankPlan: %v", err)
	}
	wantSets := []string{`"a" = NULL`, `"b" = ''`, `"c" = ''`, `"d" = '{}'::jsonb`, `"e" = '{}'::json`, `"f" = '{}'`, `"g" = ''`}
	if !reflect.DeepEqual(sets, wantSets) {
		t.Errorf("sets = %q", sets)
	}
	if changed[0] != `"a" IS NOT NULL` || changed[1] != `"b" <> ''` || changed[3] != `"d"::text <> '{}'` {
		t.Errorf("changed = %q", changed)
	}
}

func TestBlankPlanRefusesANotNullColumnWithNoBlankValueByName(t *testing.T) {
	_, _, err := blankPlan([]string{"born"}, map[string]column{"born": {dataType: "date"}})
	if err == nil || !strings.Contains(err.Error(), `"born"`) || !strings.Contains(err.Error(), "date") {
		t.Fatalf("err = %v", err)
	}
}
