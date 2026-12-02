package txwrite

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPlanValidationNamesEachWayAStepCannotRun(t *testing.T) {
	cols := map[string]string{"id": "uuid", "title": "text"}
	table := Table{Schema: "public", Name: "t", Columns: cols}
	row := func(fields string) Row { return Row{Fields: records(t, fields)[0]} }
	for name, step := range map[string]Step{
		"no rows":           {Table: table, Op: OpInsert},
		"no columns":        {Table: Table{Name: "t"}, Op: OpInsert, Rows: []Row{row(`{}`)}},
		"no table name":     {Table: Table{Columns: cols}, Op: OpInsert, Rows: []Row{row(`{}`)}},
		"an unknown op":     {Table: table, Op: "delete", Rows: []Row{row(`{}`)}},
		"an unknown column": {Table: table, Op: OpInsert, Rows: []Row{row(`{"nope":1}`)}},
		"an unknown match":  {Table: table, Op: OpUpdate, Rows: []Row{{Match: map[string]string{"nope": "1"}}}},
		"an unnamed update": {Table: table, Op: OpUpdate, Rows: []Row{row(`{"title":"x"}`)}},
	} {
		if err := (Plan{Steps: []Step{step}}).validate(); err == nil {
			t.Errorf("%s: the plan was accepted", name)
		}
	}
}

func TestHooksAreCalledWithTheCallersRequestWhenThereIsOne(t *testing.T) {
	src := httptest.NewRequest("GET", "/x?a=1", nil)
	src.Header.Set("X-Probe", "kept")
	req := bearerRequest(context.Background(), Identity{Request: src}, "PATCH", "/t")
	if req.Method != "PATCH" || req.URL.Path != "/t" || req.Header.Get("X-Probe") != "kept" || src.URL.Path != "/x" {
		t.Errorf("request = %s %s %q, source path %s", req.Method, req.URL.Path, req.Header.Get("X-Probe"), src.URL.Path)
	}
}

func TestAnInsertThatNamesNoColumnTakesTheDefaults(t *testing.T) {
	if sql := insertSQL(Table{Schema: "s", Name: "t"}, nil, "id"); !strings.Contains(sql, "DEFAULT VALUES") {
		t.Errorf("sql = %s", sql)
	}
}

func TestArgumentValuesAreCheckedAgainstTheirType(t *testing.T) {
	ok := map[string][2]string{
		"null":    {"text", `null`},
		"jsonb":   {"jsonb", `{"a":[1]}`},
		"bigint":  {"bigint", `9007199254740993`},
		"boolean": {"boolean", `true`},
		"numeric": {"numeric", `1.50`},
	}
	for name, c := range ok {
		if _, err := argValue(Arg{Type: c[0], Value: []byte(c[1])}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string][2]string{
		"jsonb that is not JSON": {"jsonb", `{`},
		"a boolean that is not":  {"boolean", `"yes"`},
		"a number as text":       {"numeric", `"1"`},
		"an integer as a string": {"integer", `"1"`},
		"text that is a number":  {"text", `1`},
	} {
		if _, err := argValue(Arg{Type: c[0], Value: []byte(c[1])}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if v, err := argValue(Arg{Type: "text"}); v != nil || err != nil {
		t.Errorf("an argument that was not given is NULL, got %v %v", v, err)
	}
}

func TestDrainEndsWhenItsContextDoes(t *testing.T) {
	e := New(Config{})
	e.pending.Add(1)
	defer e.pending.Done()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := e.Drain(ctx); err == nil {
		t.Error("Drain returned before the after hook finished and its context ended")
	}
}

func TestALoginErrorSaysWhichLoginAndWhy(t *testing.T) {
	if msg := (&LoginError{Login: "l", Reason: "r"}).Error(); !strings.Contains(msg, `"l"`) || !strings.Contains(msg, "r") {
		t.Errorf("message = %q", msg)
	}
}

func TestAnUnavailableExecutorRefusesEveryEntryPoint(t *testing.T) {
	e := New(Config{})
	if _, err := e.Begin(context.Background(), idOf("u"), BeginOptions{}); err == nil {
		t.Error("Begin")
	}
	if _, err := e.Run(context.Background(), idOf("u"), Plan{}); err == nil {
		t.Error("Run")
	}
	if _, err := e.Upsert(context.Background(), UpsertCall{Identity: idOf("u")}); err == nil {
		t.Error("Upsert")
	}
}

func TestSettingsRefuseClaimsThatCannotBeEncodedAndDefaultTheSchema(t *testing.T) {
	e := New(Config{})
	if _, err := e.settings(Identity{Claims: map[string]any{"role": AppRole, "bad": make(chan int)}}, BeginOptions{}, &connInfo{}); err == nil {
		t.Error("claims that cannot be encoded were accepted")
	}
	got, err := e.settings(Identity{Claims: map[string]any{"role": AppRole}}, BeginOptions{}, &connInfo{})
	if err != nil || got[0].value != "public" {
		t.Errorf("search_path = %v, %v, want the public schema by default", got, err)
	}
}

func TestOpenPoolReportsABadDSNAndKeepsAPoolForADatabaseThatIsNotThereYet(t *testing.T) {
	if _, err := OpenPool(context.Background(), "postgres://%zz", 1); err == nil {
		t.Error("a DSN that cannot be parsed opened a pool")
	}
	if _, err := PoolConfig("postgres://%zz", 1); err == nil {
		t.Error("PoolConfig accepted a DSN that cannot be parsed")
	}
	pool, err := OpenPool(context.Background(), "postgres://u:p@127.0.0.1:1/none?connect_timeout=1", 1)
	if err != nil || pool == nil {
		t.Fatalf("a database that is not reachable yet must leave a lazy pool, got %v %v", pool, err)
	}
	pool.Close()
}
