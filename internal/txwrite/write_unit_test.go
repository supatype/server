package txwrite

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/modelhooks"
)

func writeIdentity() Identity {
	return Identity{Claims: map[string]any{"role": AppRole, "sub": "u1"}}
}

func insertPlan(titles ...string) Plan {
	return Plan{Steps: []Step{{Table: postsTable(), Op: OpInsert, Rows: postRows(titles...)}}}
}

func updatePlan(n int) Plan {
	rows := postRows(make([]string, n)...)
	for i := range rows {
		rows[i].Match = map[string]string{"slug": rows[i].Key}
		delete(rows[i].Fields, "slug")
		rows[i].Fields["title"] = json.RawMessage(`"new"`)
	}
	return Plan{Steps: []Step{{Table: postsTable(), Op: OpUpdate, Rows: rows}}}
}

func exec(g *hookRig, cfg Config) *Executor {
	if cfg.Budget.HookConcurrency == 0 {
		cfg.Budget.HookConcurrency = 4
	}
	return New(cfg, WithHooks(g.runner, nil))
}

func write(t *testing.T, ex *Executor, id Identity, plan Plan) *Error {
	t.Helper()
	_, err := ex.Run(context.Background(), id, plan)
	if err == nil {
		t.Fatal("want an error")
	}
	return answer(t, err)
}

// T25: a write arriving at the hook depth limit is refused with 508, no hook called, no SQL sent.
func TestT25DepthLimitRefusesBeforeAnythingRuns(t *testing.T) {
	g := newHookRig(t, beforeOn("posts", 0), nil, nil, nil)
	ex := exec(g, Config{Pool: failingPool{t}})
	id := writeIdentity()
	id.Depth = modelhooks.MaxHookDepth
	e := write(t, ex, id, insertPlan("a"))
	if e.Status != http.StatusLoopDetected || e.Code != CodeRefused {
		t.Fatalf("answer = %+v, want 508 refused", e)
	}
	if n := len(g.calls); n != 0 {
		t.Fatalf("%d hook calls at the depth limit, want none", n)
	}
}

// A table with no hook work is not refused at the depth limit: only a hooked write loops.
func TestDepthLimitDoesNotRefuseAnUnhookedTable(t *testing.T) {
	g := newHookRig(t, beforeOn("other", 0), nil, nil, nil)
	id := writeIdentity()
	id.Depth = modelhooks.MaxHookDepth
	if err := exec(g, Config{Pool: failingPool{t}}).refuseTooDeep(context.Background(), id, exec(g, Config{}).newWork(context.Background(), id, insertPlan("a"))); err != nil {
		t.Fatalf("refused an unhooked table: %v", err)
	}
}

// T13: keys that are the same as written are refused before any SQL, whatever their JSON type.
func TestT13RawDuplicateKeysAreRefusedBeforeSQL(t *testing.T) {
	ex := New(Config{Pool: failingPool{t}})
	for name, recs := range map[string][]string{
		"same string":      {`{"slug":"a"}`, `{"slug":"a"}`},
		"number and text":  {`{"slug":1}`, `{"slug":"1"}`},
		"after a distinct": {`{"slug":"x"}`, `{"slug":"y"}`, `{"slug":"x"}`},
	} {
		t.Run(name, func(t *testing.T) {
			var call UpsertCall
			call.Table = postsTable()
			for _, r := range recs {
				var rec map[string]json.RawMessage
				_ = json.Unmarshal([]byte(r), &rec)
				call.Records = append(call.Records, rec)
			}
			_, err := ex.Upsert(context.Background(), call)
			if e := answer(t, err); e.Status != http.StatusBadRequest || e.Code != CodeDuplicateKey {
				t.Fatalf("answer = %+v, want 400 duplicate_key", e)
			}
		})
	}
}

func TestUpsertRefusesAMalformedCallBeforeSQL(t *testing.T) {
	ex := New(Config{Pool: failingPool{t}})
	rec := map[string]json.RawMessage{"slug": json.RawMessage(`"a"`)}
	many := make([]map[string]json.RawMessage, UpsertMaxRecords+1)
	for i := range many {
		many[i] = map[string]json.RawMessage{"slug": json.RawMessage(`"k` + strings.Repeat("x", i) + `"`)}
	}
	noKey := postsTable()
	noKey.UpsertKey = ""
	for name, call := range map[string]UpsertCall{
		"none":          {Table: postsTable()},
		"51":            {Table: postsTable(), Records: many},
		"no upsert key": {Table: noKey, Records: []map[string]json.RawMessage{rec}},
		"key missing":   {Table: postsTable(), Records: []map[string]json.RawMessage{{"title": json.RawMessage(`"x"`)}}},
		"key null":      {Table: postsTable(), Records: []map[string]json.RawMessage{{"slug": json.RawMessage(`null`)}}},
		"key object":    {Table: postsTable(), Records: []map[string]json.RawMessage{{"slug": json.RawMessage(`{"a":1}`)}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ex.Upsert(context.Background(), call)
			if e := answer(t, err); e.Status != http.StatusBadRequest || e.Code != CodeInvalidInput {
				t.Fatalf("answer = %+v, want 400 invalid_input", e)
			}
		})
	}
}

// T16, first half: a validator refusing record 3 ends the call and no before hook has been called.
func TestT16ValidatorRefusalCallsNoBeforeHook(t *testing.T) {
	hooks := beforeOn("posts", 0)
	validators := map[string]modelhooks.TableValidatorsView{"posts": {"title": {Function: "v"}}}
	g := newHookRig(t, hooks, validators, nil, func(w http.ResponseWriter, event string, body []byte) {
		if event == modelhooks.EventBeforeValidate && strings.Contains(string(body), `"t3"`) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"no t3"}`))
		}
	})
	e := write(t, exec(g, Config{Pool: failingPool{t}}), writeIdentity(), insertPlan("t0", "t1", "t2", "t3", "t4"))
	if e.Status != http.StatusUnprocessableEntity || e.Code != CodeValidation || e.Field != "title" || e.Key != "sd" || e.Message != "no t3" {
		t.Fatalf("answer = %+v, want 422 validation_failed on title for record sd", e)
	}
	if n := g.count(modelhooks.EventBeforeChange); n != 0 {
		t.Fatalf("before hook ran %d times after a validator refusal, want 0", n)
	}
}

// T16, second half: a before hook refusing one record is the hook's own answer, keyed to the record,
// and the hooks of the records after it never ran when they run one at a time.
func TestT16BeforeHookRefusalIsKeyedAndVerbatim(t *testing.T) {
	var g *hookRig
	g = newHookRig(t, beforeOn("posts", 0), nil, nil, func(w http.ResponseWriter, event string, _ []byte) {
		if g.count(event) == 4 {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"why":"nope"}`))
		}
	})
	cfg := Config{Pool: failingPool{t}, Budget: Budget{HookConcurrency: 1}}
	e := write(t, exec(g, cfg), writeIdentity(), updatePlan(6))
	if e.Status != http.StatusConflict || e.Code != CodeRefused || e.Key != "sd" || string(e.Body) != `{"why":"nope"}` {
		t.Fatalf("answer = %+v body %s, want the hook's 409 for record sd, verbatim", e, e.Body)
	}
	if n := g.count(modelhooks.EventBeforeChange); n != 4 {
		t.Fatalf("%d before hook calls, want 4: records after the refusal are not called", n)
	}
}

func TestAnUnavailableBeforeHookIs503(t *testing.T) {
	g := newHookRig(t, beforeOn("posts", 0), nil, nil, func(w http.ResponseWriter, _ string, _ []byte) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	e := write(t, exec(g, Config{Pool: failingPool{t}}), writeIdentity(), insertPlan("a"))
	if e.Status != http.StatusServiceUnavailable || e.Code != CodeHookUnavailable {
		t.Fatalf("answer = %+v, want 503 hook_unavailable", e)
	}
}

// T23: slow hooks spend Budget.Hooks, the call answers 504, and no transaction was opened.
func TestT23SlowHooksSpendTheHookBudget(t *testing.T) {
	g := newHookRig(t, beforeOn("posts", 0), nil, nil, func(w http.ResponseWriter, _ string, _ []byte) {
		time.Sleep(100 * time.Millisecond)
	})
	cfg := Config{Pool: failingPool{t}, Budget: Budget{Total: 5 * time.Second, Hooks: 300 * time.Millisecond, HookConcurrency: 4}}
	start := time.Now()
	e := write(t, exec(g, cfg), writeIdentity(), updatePlan(40))
	if e.Status != http.StatusGatewayTimeout || e.Code != CodeTimeout {
		t.Fatalf("answer = %+v, want 504 timeout", e)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("took %s, want it to stop near the 300ms hook budget", took)
	}
	if n := g.count(modelhooks.EventBeforeChange); n >= 40 {
		t.Fatalf("%d hook calls, want the budget to stop the rest", n)
	}
}

// T15: the call's own budget ends it with a 504 before the MCP's 15s upstream timeout would.
func TestT15TheTotalBudgetEndsTheCall(t *testing.T) {
	g := newHookRig(t, beforeOn("posts", 0), nil, nil, func(w http.ResponseWriter, _ string, _ []byte) {
		time.Sleep(time.Second)
	})
	cfg := Config{Pool: failingPool{t}, Budget: Budget{Total: 150 * time.Millisecond, Hooks: 5 * time.Second}}
	start := time.Now()
	e := write(t, exec(g, cfg), writeIdentity(), insertPlan("a"))
	if e.Status != http.StatusGatewayTimeout {
		t.Fatalf("answer = %+v, want 504", e)
	}
	if took := time.Since(start); took > 600*time.Millisecond {
		t.Fatalf("took %s, want about the 150ms total budget", took)
	}
}

// T10 (write path): a hook answer that breaks the plan is hook_invalid, and the name it carried never
// reaches SQL because every column is checked against the table's own.
func TestHookAnswersThatBreakThePlanAreHookInvalid(t *testing.T) {
	rows := func(s string) func(http.ResponseWriter, string, []byte) {
		return func(w http.ResponseWriter, _ string, _ []byte) { _, _ = w.Write([]byte(s)) }
	}
	for name, tc := range map[string]struct {
		plan   Plan
		answer string
	}{
		"fewer rows":      {insertPlan("a", "b"), `{"rows":[{"slug":"sa","title":"x"}]}`},
		"changed key":     {insertPlan("a"), `{"rows":[{"slug":"other","title":"x"}]}`},
		"hostile column":  {insertPlan("a"), `{"rows":[{"slug":"sa","x\"; drop table t; --":"x"}]}`},
		"not rows":        {insertPlan("a"), `{"rows":{"slug":"sa"}}`},
		"patch key moved": {updatePlan(1), `{"patch":{"slug":"other"}}`},
		"patch column":    {updatePlan(1), `{"patch":{"nope":"x"}}`},
		"patch not json":  {updatePlan(1), `{"patch":[1]}`},
	} {
		t.Run(name, func(t *testing.T) {
			g := newHookRig(t, beforeOn("posts", 0), nil, nil, rows(tc.answer))
			e := write(t, exec(g, Config{Pool: failingPool{t}}), writeIdentity(), tc.plan)
			if e.Status != http.StatusBadGateway || e.Code != CodeHookInvalid {
				t.Fatalf("answer = %+v, want 502 hook_invalid", e)
			}
		})
	}
}

func TestPlanValidationRefusesWhatCannotRun(t *testing.T) {
	good := insertPlan("a")
	unknownColumn := insertPlan("a")
	unknownColumn.Steps[0].Rows[0].Fields["nope"] = json.RawMessage(`1`)
	badRef := insertPlan("a")
	badRef.Steps[0].Rows[0].From = map[string]Ref{"title": {Step: 0, Row: 0, Column: "id"}}
	noMatch := updatePlan(1)
	noMatch.Steps[0].Rows[0].Match = nil
	for name, plan := range map[string]Plan{
		"no steps": {}, "unknown column": unknownColumn, "forward ref": badRef, "update with no match": noMatch,
	} {
		t.Run(name, func(t *testing.T) {
			e := write(t, New(Config{Pool: failingPool{t}}), writeIdentity(), plan)
			if e.Code != CodeInvalidInput {
				t.Fatalf("answer = %+v, want invalid_input", e)
			}
		})
	}
	if err := good.validate(); err != nil {
		t.Fatalf("a good plan was refused: %v", err)
	}
}

// The statements name only columns of the table, sanitised, and bind every value.
func TestStatementsSanitiseIdentifiersAndBindValues(t *testing.T) {
	tbl := postsTable()
	tbl.Columns[`x"; drop table t; --`] = "text"
	sql := insertSQL(tbl, []string{`x"; drop table t; --`}, returningList(tbl, true, []string{"id"}))
	if !strings.Contains(sql, `"x""; drop table t; --"`) || strings.Contains(sql, `x"; drop`) {
		t.Fatalf("identifier not sanitised: %s", sql)
	}
	if !strings.Contains(sql, "$1::jsonb") || !strings.Contains(sql, `"id" AS "__st_r_id"`) || !strings.Contains(sql, `"id" AS "__st_k_id"`) {
		t.Fatalf("unexpected statement: %s", sql)
	}
	up, args := updateSQL(tbl, []string{"title"}, map[string]string{"slug": "a"}, returningList(tbl, false, nil), `{"title":"t"}`)
	if !strings.Contains(up, `WHERE "slug" = $2::text::text`) || len(args) != 2 || args[0] != `{"title":"t"}` || args[1] != "a" {
		t.Fatalf("update = %s %v", up, args)
	}
	read, readArgs := updateSQL(tbl, nil, map[string]string{"slug": "a"}, "x", "{}")
	if strings.Contains(read, "UPDATE") || strings.Contains(read, "$2") || len(readArgs) != 1 || readArgs[0] != "a" {
		t.Fatalf("an update with nothing to change must only read, binding no payload: %s %v", read, readArgs)
	}
}

// A table with only an after hook is refused at the depth limit as well, as the middleware does for any
// hooked table: the loop an after hook can start is the one the limit exists for.
func TestDepthLimitRefusesATableWithOnlyAnAfterHook(t *testing.T) {
	g := newHookRig(t, afterOn("posts"), nil, nil, nil)
	id := writeIdentity()
	id.Depth = modelhooks.MaxHookDepth
	e := write(t, exec(g, Config{Pool: failingPool{t}}), id, insertPlan("a"))
	if e.Status != http.StatusLoopDetected {
		t.Fatalf("answer = %+v, want 508", e)
	}
}
