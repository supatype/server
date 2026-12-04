package txwrite

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/supatype/server/internal/modelhooks"
)

func TestARefusalWithAFieldTakesItsMessageFromTheBody(t *testing.T) {
	e := refusalError(&modelhooks.Refusal{Status: 422, Field: "title", Body: json.RawMessage(`{"error":"too short"}`)}, Row{Key: "k"})
	if e.Code != CodeValidation || e.Message != "too short" || e.Field != "title" {
		t.Errorf("got %+v", e)
	}
	e = refusalError(&modelhooks.Refusal{Status: 422, Field: "title", Body: json.RawMessage(`{"error":"x","message":"the message"}`)}, Row{Key: "k"})
	if e.Message != "the message" {
		t.Errorf("message = %q", e.Message)
	}
}

func TestAPatchThatRepeatsTheKeyIsAcceptedWithoutIt(t *testing.T) {
	s := Step{Table: postsTable(), Op: OpUpdate}
	row := Row{Key: "sa", rawKey: "sa"}
	fields, err := s.checkPatch(row, []byte(`{"slug":"sa","title":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, has := fields["slug"]; has || len(fields) != 1 {
		t.Errorf("fields = %v, want the title alone", fields)
	}
	if _, err := s.checkPatch(row, []byte(`{"slug":"other"}`)); err == nil {
		t.Error("a patch that changes the key was accepted")
	}
}

func TestJSONTextRefusesAStringItCannotRead(t *testing.T) {
	if _, ok := jsonText(json.RawMessage(`"abc`)); ok {
		t.Error("an unterminated string was read")
	}
}

func TestKeysOfGivesNothingWhenARowDidNotGiveItsKeyBack(t *testing.T) {
	rows := []writtenRow{{extras: map[string]json.RawMessage{}}}
	if keysOf(postsTable(), rows) != nil || keysOf(Table{}, rows) != nil {
		t.Error("keys were made up")
	}
	rows[0].extras[extraKey+"id"] = json.RawMessage(`"1"`)
	if got := keysOf(postsTable(), rows); len(got) != 1 || got[0]["id"] != "1" {
		t.Errorf("keys = %v", got)
	}
}

func TestAnUpsertThatLostAnOutcomeIsInternal(t *testing.T) {
	p := &upsertPrep{canon: []string{"a", "b"}}
	_, err := p.results([]Written{{Step: 0, Index: 0}}, []string{OutcomeCreated})
	if e, ok := err.(*Error); !ok || e.Code != CodeInternal {
		t.Errorf("err = %v, want internal", err)
	}
}

func TestReadRefusesAFunctionThatIsNotInOneSchemaBeforeAnySQL(t *testing.T) {
	_, err := New(Config{Pool: failingPool{t}}).Read(context.Background(), ReadCall{Identity: idOf("u")})
	assertAnswer(t, err, http.StatusBadRequest, CodeInvalidInput)
}

func TestAfterHooksAreMarkedAndFiredForTheStepsThatHaveThem(t *testing.T) {
	after := &modelhooks.AfterRows{
		Marks: modelhooks.NewRequestPathMarks("secret-secret-secret-secret-secret"),
		Shapes: func(*http.Request) modelhooks.ShapeFunc {
			return func(string) (modelhooks.TableShape, bool) { return modelhooks.TableShape{}, true }
		},
	}
	rig := newHookRig(t, afterOn("posts"), nil, after, nil)
	e := New(Config{}, WithHooks(rig.runner, after))
	id := Identity{Claims: map[string]any{"role": AppRole}}
	mk := func(op Op, table string, fields ...string) stepWork {
		s := Step{Table: postsTable(), Op: op}
		s.Table.Name = table
		for _, f := range fields {
			s.Rows = append(s.Rows, Row{Fields: records(t, f)[0]})
		}
		w := stepWork{step: s, rows: s.Rows}
		w.target = rig.runner.TargetFor(httptestRequest(), table, hookOp(op))
		return w
	}
	none := mk(OpInsert, "plain", `{"title":"x"}`)
	has := mk(OpInsert, "posts", `{"title":"x"}`)
	if got := e.afterMark(context.Background(), id, []stepWork{none, has}); got == "" {
		t.Error("no mark for a table whose after hook fires on this path")
	}
	if got := e.afterMark(context.Background(), id, []stepWork{none}); got != "" {
		t.Errorf("mark = %q for a step with no after hook", got)
	}

	upd := mk(OpUpdate, "posts", `{}`, `{"title":"y"}`)
	e.fireStep(context.Background(), id, upd, []writtenRow{{}, {}})
	deadline := time.Now().Add(2 * time.Second)
	for rig.count("afterChange") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := rig.count("afterChange"); n != 1 {
		t.Errorf("after hook calls = %d, want 1: a row with nothing written is not announced", n)
	}
}

// A single slow hook that outlives the hook budget ends the call with a timeout, and nothing is sent.
func TestOneSlowHookPastTheHookBudgetIsATimeout(t *testing.T) {
	g := newHookRig(t, beforeOn("posts", 0), nil, nil, func(w http.ResponseWriter, _ string, _ []byte) {
		time.Sleep(300 * time.Millisecond)
	})
	cfg := Config{Pool: failingPool{t}, Budget: Budget{Total: 5 * time.Second, Hooks: 100 * time.Millisecond, HookConcurrency: 4}}
	e := write(t, exec(g, cfg), writeIdentity(), insertPlan("a"))
	if e.Status != http.StatusGatewayTimeout {
		t.Errorf("answer = %+v, want 504", e)
	}
}

// A step that takes a value from an earlier one runs its validators inside the transaction, after the value
// is filled in. A refusal there is the validator's, and a value the earlier step did not give back is ours.
func TestAStepThatTakesAValueRunsItsValidatorsInTheTransaction(t *testing.T) {
	validators := map[string]modelhooks.TableValidatorsView{"posts": {"title": {Function: "v"}}}
	g := newHookRig(t, nil, validators, nil, func(w http.ResponseWriter, _ string, _ []byte) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"no"}`))
	})
	e := exec(g, Config{})
	id := writeIdentity()
	step := Step{Table: postsTable(), Op: OpInsert, Rows: []Row{{Key: "k", From: map[string]Ref{"id": {Step: 0, Row: 0, Column: "id"}}}}}
	step.Rows[0].Fields = map[string]json.RawMessage{"title": json.RawMessage(`"x"`)}
	works := []stepWork{{}, {step: step, rows: step.Rows}}
	works[1].target = g.runner.TargetFor(httptestRequest(), "posts", hookOp(OpInsert))

	given := [][]writtenRow{{{extras: map[string]json.RawMessage{extraRef + "id": json.RawMessage(`"1"`)}}}}
	err := e.hooksInTransaction(context.Background(), id, works, 1, given)
	if x, ok := err.(*Error); !ok || x.Code != CodeValidation {
		t.Errorf("err = %v, want the validator's refusal", err)
	}
	missing := [][]writtenRow{{{extras: map[string]json.RawMessage{}}}}
	err = e.hooksInTransaction(context.Background(), id, works, 1, missing)
	if x, ok := err.(*Error); !ok || x.Code != CodeInternal {
		t.Errorf("err = %v, want internal for a value the earlier step did not give back", err)
	}
	noFields := Step{Table: postsTable(), Op: OpInsert, Rows: []Row{{Key: "k", From: step.Rows[0].From}}}
	works[1] = stepWork{step: noFields, rows: noFields.Rows}
	if err := e.hooksInTransaction(context.Background(), id, works, 1, given); err != nil {
		t.Errorf("a row that is only its references: %v", err)
	}
}
