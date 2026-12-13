package sync

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
)

func decode(t *testing.T, raw string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

const orderBody = `{"id":"o-1","updated_at":"2026-12-01T10:00:00Z","total":"12.50","status":"paid",
	"items":[{"id":"i-1","sku":"A"},{"id":"i-2","sku":"B"}]}`

func TestANewerVersionIsSavedWithItsChildren(t *testing.T) {
	db := &fakeDB{}
	tx, _ := db.Begin(context.Background())
	in := Incoming{Tenant: testTenant, Object: decode(t, orderBody), Version: "2026-12-01T10:00:00Z"}

	res, err := Apply(context.Background(), tx, Target{Schema: "workspace", Table: "orders"}, orderSource(), in)
	if err != nil || !res.Saved || res.Children != 2 {
		t.Fatalf("Apply = %+v, %v", res, err)
	}
	w := db.writes()
	if len(w) != 4 {
		t.Fatalf("want parent, two children, one child cleanup; got %d statements: %+v", len(w), w)
	}
	parent := w[0]
	if !strings.HasPrefix(parent.sql, `INSERT INTO "workspace"."orders" AS t ("account", "external_id", "raw", "status", "total", "updated")`) {
		t.Errorf("parent insert = %s", parent.sql)
	}
	if !strings.Contains(parent.sql, `ON CONFLICT ("account", "external_id") DO UPDATE SET`) {
		t.Errorf("no conflict target on the (tenant, id) index: %s", parent.sql)
	}
	if !strings.HasSuffix(parent.sql, `WHERE t."updated" IS NULL OR EXCLUDED."updated" >= t."updated"`) {
		t.Errorf("no version guard: %s", parent.sql)
	}
	if parent.args[0] != testTenant || parent.args[1] != "o-1" || parent.args[5] != "2026-12-01T10:00:00Z" {
		t.Errorf("parent args = %v", parent.args)
	}
	if raw, ok := parent.args[2].([]byte); !ok || !strings.Contains(string(raw), `"o-1"`) {
		t.Errorf("the whole record is not kept: %v", parent.args[2])
	}
}

func TestAnOlderVersionIsSkippedAndItsChildrenAreNotWritten(t *testing.T) {
	db := &fakeDB{exec: func(stmt) (int64, error) { return 0, nil }} // the guard held the stored row back
	tx, _ := db.Begin(context.Background())
	in := Incoming{Tenant: testTenant, Object: decode(t, orderBody), Version: "2020-01-01T00:00:00Z"}

	res, err := Apply(context.Background(), tx, Target{Table: "orders"}, orderSource(), in)
	if err != nil || res.Saved || res.Children != 0 {
		t.Fatalf("Apply = %+v, %v", res, err)
	}
	if n := len(db.writes()); n != 1 {
		t.Errorf("only the guarded upsert may run, got %d statements", n)
	}
	if !strings.Contains(db.writes()[0].sql, `"public"."orders"`) {
		t.Errorf("an empty schema must mean public: %s", db.writes()[0].sql)
	}
}

func TestChildrenAreReplacedAsASet(t *testing.T) {
	db := &fakeDB{}
	tx, _ := db.Begin(context.Background())
	in := Incoming{Tenant: testTenant, Object: decode(t, orderBody), Version: "v"}
	if _, err := Apply(context.Background(), tx, Target{Schema: "s", Table: "orders"}, orderSource(), in); err != nil {
		t.Fatal(err)
	}
	w := db.writes()
	if !strings.HasPrefix(w[1].sql, `INSERT INTO "s"."order_items" AS t ("account", "external_id", "order_id", "sku")`) ||
		w[1].args[1] != "i-1" || w[1].args[2] != "o-1" {
		t.Errorf("first child = %+v", w[1])
	}
	del := w[3]
	want := `DELETE FROM "s"."order_items" WHERE "order_id" = $1 AND "account" = $2 AND "external_id"::text <> ALL($3::text[])`
	if del.sql != want {
		t.Errorf("cleanup = %s", del.sql)
	}
	kept, _ := del.args[2].([]string)
	if len(kept) != 2 || kept[0] != "i-1" || kept[1] != "i-2" {
		t.Errorf("kept ids = %v", del.args[2])
	}
}

func TestAMissingChildListEmptiesTheChildren(t *testing.T) {
	db := &fakeDB{}
	tx, _ := db.Begin(context.Background())
	in := Incoming{Tenant: testTenant, Object: decode(t, `{"id":"o-1","updated_at":"v"}`), Version: "v"}
	res, err := Apply(context.Background(), tx, Target{Table: "orders"}, orderSource(), in)
	if err != nil || res.Children != 0 {
		t.Fatalf("Apply = %+v, %v", res, err)
	}
	w := db.writes()
	if kept, _ := w[1].args[2].([]string); len(w) != 2 || len(kept) != 0 {
		t.Errorf("an absent list must delete every child: %+v", w)
	}
}

func TestChildErrors(t *testing.T) {
	cases := map[string]string{
		"list":  `{"id":"o-1","items":"nope"}`,
		"no id": `{"id":"o-1","items":[{"sku":"A"}]}`,
	}
	for name, body := range cases {
		db := &fakeDB{}
		tx, _ := db.Begin(context.Background())
		in := Incoming{Tenant: testTenant, Object: decode(t, body), Version: "v"}
		if _, err := Apply(context.Background(), tx, Target{Table: "orders"}, orderSource(), in); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestAChildWithoutATenantColumnAndKeepIsScopedByParentOnly(t *testing.T) {
	src := orderSource()
	src.Children[0].Columns.Tenant = ""
	src.Children[0].Keep = "raw"
	db := &fakeDB{}
	tx, _ := db.Begin(context.Background())
	in := Incoming{Tenant: testTenant, Object: decode(t, orderBody), Version: "v"}
	if _, err := Apply(context.Background(), tx, Target{Table: "orders"}, src, in); err != nil {
		t.Fatal(err)
	}
	w := db.writes()
	if !strings.Contains(w[1].sql, `ON CONFLICT ("external_id")`) || len(w[1].args) != 4 {
		t.Errorf("child insert = %+v", w[1])
	}
	if !strings.Contains(w[3].sql, `WHERE "order_id" = $1 AND "external_id"::text <> ALL($2::text[])`) {
		t.Errorf("cleanup = %s", w[3].sql)
	}
}

func TestSaveErrorsAreReported(t *testing.T) {
	in := Incoming{Tenant: testTenant, Object: decode(t, orderBody), Version: "v"}
	boom := errors.New("boom")
	for name, failAt := range map[string]string{"parent": "orders", "child": "order_items\" AS", "cleanup": "DELETE"} {
		db := &fakeDB{exec: func(s stmt) (int64, error) {
			if strings.Contains(s.sql, failAt) {
				return 0, boom
			}
			return 1, nil
		}}
		tx, _ := db.Begin(context.Background())
		if _, err := Apply(context.Background(), tx, Target{Table: "orders"}, orderSource(), in); !errors.Is(err, boom) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestMapRowRefusesARecordWithoutAnID(t *testing.T) {
	_, err := MapRow(orderSource(), Incoming{Object: decode(t, `{"total":"1"}`)})
	if !errors.Is(err, errNoID) {
		t.Errorf("err = %v", err)
	}
	_, err = Apply(context.Background(), nil, Target{}, orderSource(), Incoming{Object: decode(t, `{"total":"1"}`)})
	if !errors.Is(err, errNoID) {
		t.Errorf("Apply err = %v", err)
	}
}

func TestMapRowMapsNumbersObjectsAndMissingPaths(t *testing.T) {
	src := spec.Source{
		ID: "id", Columns: spec.SourceColumns{ID: "ext"},
		Map: map[string]string{"n": "n", "meta": "meta", "gone": "nope", "ext": "id"},
	}
	row, err := MapRow(src, Incoming{Object: decodeNumbers(t, `{"id":9007199254740993,"n":1.50,"meta":{"a":[1]}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if row["ext"] != "9007199254740993" || row["n"] != "1.50" || row["gone"] != nil {
		t.Errorf("row = %v", row)
	}
	if raw, _ := row["meta"].([]byte); string(raw) != `{"a":[1]}` {
		t.Errorf("an object must travel as JSON: %v", row["meta"])
	}
	if _, has := row["tenant"]; has {
		t.Error("no tenant column was declared")
	}
}

func decodeNumbers(t *testing.T, raw string) any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestARecordWithNoVersionColumnIsSavedWithoutAGuard(t *testing.T) {
	src := orderSource()
	src.Columns.Version, src.Version = "", nil
	db := &fakeDB{}
	tx, _ := db.Begin(context.Background())
	if _, err := Apply(context.Background(), tx, Target{Table: "orders"}, src, Incoming{Tenant: testTenant, Object: decode(t, orderBody)}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(db.writes()[0].sql, "WHERE") {
		t.Errorf("a guard without a version: %s", db.writes()[0].sql)
	}
}

func TestAKeyOnlyRowStillGetsAValidUpdateClause(t *testing.T) {
	sql, _ := upsertStatement(`"s"."t"`, []string{"id"}, Row{"id": "1"}, "")
	if !strings.HasSuffix(sql, `DO UPDATE SET "id" = EXCLUDED."id"`) {
		t.Errorf("sql = %s", sql)
	}
}

func TestIdentifiersAreQuotedNotInterpolated(t *testing.T) {
	sql, args := upsertStatement(Target{Table: `or"ders; drop`}.ident(), []string{"id"}, Row{"id": "1", `x" or 1=1 --`: "v"}, "")
	if !strings.Contains(sql, `"or""ders; drop"`) || !strings.Contains(sql, `"x"" or 1=1 --"`) {
		t.Errorf("sql = %s", sql)
	}
	if strings.Contains(sql, "'v'") || len(args) != 2 {
		t.Errorf("a value reached the SQL text: %s %v", sql, args)
	}
}

func TestRemoveDeletesChildrenThenTheRecord(t *testing.T) {
	db := &fakeDB{}
	tx, _ := db.Begin(context.Background())
	n, err := Remove(context.Background(), tx, Target{Schema: "s", Table: "orders"}, orderSource(), testTenant, "o-1")
	if err != nil || n != 1 {
		t.Fatalf("Remove = %d, %v", n, err)
	}
	w := db.writes()
	if len(w) != 2 || w[0].sql != `DELETE FROM "s"."order_items" WHERE "order_id" = $1 AND "account" = $2` {
		t.Fatalf("statements = %+v", w)
	}
	if w[1].sql != `DELETE FROM "s"."orders" WHERE "account" = $1 AND "external_id" = $2` || w[1].args[0] != testTenant || w[1].args[1] != "o-1" {
		t.Errorf("record delete = %+v", w[1])
	}
}

func TestRemoveWithoutATenantColumnDeletesByIDAlone(t *testing.T) {
	src := orderSource()
	src.Columns.Tenant, src.Children = "", nil
	db := &fakeDB{}
	tx, _ := db.Begin(context.Background())
	if _, err := Remove(context.Background(), tx, Target{Table: "orders"}, src, "", "o-1"); err != nil {
		t.Fatal(err)
	}
	if got := db.writes()[0]; got.sql != `DELETE FROM "public"."orders" WHERE "external_id" = $1` || len(got.args) != 1 {
		t.Errorf("delete = %+v", got)
	}
}

func TestRemoveErrors(t *testing.T) {
	boom := errors.New("boom")
	for name, failAt := range map[string]string{"children": "order_items", "record": `"orders"`} {
		db := &fakeDB{exec: func(s stmt) (int64, error) {
			if strings.Contains(s.sql, failAt) {
				return 0, boom
			}
			return 1, nil
		}}
		tx, _ := db.Begin(context.Background())
		if _, err := Remove(context.Background(), tx, Target{Table: "orders"}, orderSource(), testTenant, "o-1"); !errors.Is(err, boom) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestRowText(t *testing.T) {
	for in, want := range map[any]string{nil: "", "a": "a", 7: "7", true: "true"} {
		if got := rowText(in); got != want {
			t.Errorf("rowText(%v) = %q, want %q", in, got, want)
		}
	}
	if rowText([]byte("b")) != "b" {
		t.Error("bytes")
	}
}

func TestScalarOfAnUnmarshalableValueIsNull(t *testing.T) {
	if scalar(map[string]any{"f": func() {}}) != nil {
		t.Error("a value that cannot be JSON must become NULL, not panic")
	}
	if scalar("x") != "x" || scalar(true) != true {
		t.Error("plain values pass through")
	}
}

func TestMapRowRefusesAKeepThatCannotBeJSON(t *testing.T) {
	src := orderSource()
	_, err := MapRow(src, Incoming{Object: map[string]any{"id": "1", "bad": func() {}}})
	if err == nil {
		t.Error("want an error")
	}
	if _, err := childRow(src.Children[0], "t", "p", map[string]any{"id": "1"}); err != nil {
		t.Error(err)
	}
	child := src.Children[0]
	child.Keep = "raw"
	if _, err := childRow(child, "t", "p", map[string]any{"id": "1", "bad": func() {}}); err == nil {
		t.Error("want an error for a child that cannot be kept")
	}
}

// firstArg is the tenant parameter of a parent upsert: the conflict columns come first, tenant first.
func firstArg(t *testing.T, db *fakeDB) any {
	t.Helper()
	w := db.writes()
	if len(w) == 0 {
		t.Fatal("nothing was written")
	}
	return w[0].args[0]
}

func TestTheTenantIsWrittenOnAnInsertAndOnAnUpdate(t *testing.T) {
	for _, call := range []string{"insert", "update"} {
		db := &fakeDB{}
		tx, _ := db.Begin(context.Background())
		in := Incoming{Tenant: testTenant, Object: decode(t, orderBody), Version: "2026-12-01T10:00:00Z"}
		// Both are the same statement: the row is new, or it matches the stored (tenant, id) and is updated.
		if _, err := Apply(context.Background(), tx, Target{Table: "orders"}, orderSource(), in); err != nil {
			t.Fatalf("%s: %v", call, err)
		}
		sql := db.writes()[0].sql
		if !strings.Contains(sql, `("account", "external_id", `) || !strings.Contains(sql, `ON CONFLICT ("account", "external_id") DO UPDATE`) {
			t.Errorf("%s: the tenant column is not part of the write: %s", call, sql)
		}
		if got := firstArg(t, db); got != testTenant {
			t.Errorf("%s: tenant written = %v, want %s", call, got, testTenant)
		}
	}
}

func TestABodyThatNamesAnotherTenantCannotChangeIt(t *testing.T) {
	src := orderSource()
	src.Map = map[string]string{"total": "total", "account": "owner"}
	body := decode(t, `{"id":"o-1","updated_at":"v","total":"1","owner":"someone-else"}`)
	db := &fakeDB{}
	tx, _ := db.Begin(context.Background())
	if _, err := Apply(context.Background(), tx, Target{Table: "orders"}, src, Incoming{Tenant: testTenant, Object: body, Version: "v"}); err != nil {
		t.Fatal(err)
	}
	for _, arg := range db.writes()[0].args {
		if arg == "someone-else" {
			t.Fatalf("the body's tenant was written: %v", db.writes()[0].args)
		}
	}
	if got := firstArg(t, db); got != testTenant {
		t.Errorf("tenant written = %v, want %s", got, testTenant)
	}
}

func TestARowThatCarriesAnotherTenantIsStampedWithTheSyncedOne(t *testing.T) {
	row := Row{"external_id": "o-1", "account": "someone-else", "total": "1"}
	in := Incoming{Tenant: testTenant, Object: decode(t, `{"id":"o-1"}`)}
	db := &fakeDB{}
	tx, _ := db.Begin(context.Background())
	if _, err := ApplyRows(context.Background(), tx, Target{Table: "orders"}, orderSource(), in, []Row{row}); err != nil {
		t.Fatal(err)
	}
	if got := firstArg(t, db); got != testTenant {
		t.Errorf("tenant written = %v, want %s", got, testTenant)
	}
	if row["account"] != "someone-else" {
		t.Error("the caller's row was changed")
	}
}

func TestAModelWithNoTenantColumnKeepsItsRowAsItIs(t *testing.T) {
	src := orderSource()
	src.Columns.Tenant = ""
	row := Row{"external_id": "o-1"}
	if got := stampTenant(src, testTenant, row); len(got) != 1 {
		t.Errorf("row = %v", got)
	}
}
