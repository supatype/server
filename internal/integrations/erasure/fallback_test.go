package erasure

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
)

// fallbackRules has a model that names a fallback column and a tenant column, one that names a
// fallback column and no tenant column, and one that names no fallback column at all.
func fallbackRules() map[string]spec.Erasure {
	return map[string]spec.Erasure{
		"people":   {Tenant: "account", Subject: "person_id", Personal: []string{"email", "name"}, SubjectFallback: "email"},
		"invoices": {Subject: "person_id", Personal: []string{"contact"}, SubjectFallback: "contact"},
		"notes":    {Tenant: "account", Subject: "person_id", Personal: []string{"body"}},
	}
}

func fallbackDB() *fakeDB {
	return &fakeDB{script: script{
		query: func(s stmt) ([][]any, error) {
			switch s.args[1] {
			case "people":
				return columnsFor(map[string]column{"email": {nullable: true, dataType: "text"}, "name": {nullable: true, dataType: "text"}}), nil
			case "invoices":
				return columnsFor(map[string]column{"contact": {nullable: true, dataType: "text"}}), nil
			}
			return columnsFor(map[string]column{"body": {nullable: true, dataType: "text"}}), nil
		},
		exec: func(s stmt) (int64, error) { return 2, nil },
	}}
}

func TestSubjectFallbackBlanksByTheFallbackColumnWithinTheTenant(t *testing.T) {
	db := fallbackDB()
	e, _ := newTestEraser(db, fallbackRules())
	rep, err := e.SubjectFallback(context.Background(), "acct-42", "person@example.test")
	if err != nil {
		t.Fatalf("SubjectFallback: %v", err)
	}
	writes := db.writes()
	if len(writes) != 2 {
		t.Fatalf("writes = %d, want 2 (a model with no subjectFallback is left alone): %+v", len(writes), writes)
	}
	wantInvoices := `UPDATE "workspace"."invoices" SET "contact" = NULL WHERE "contact"::text = $1 AND ("contact" IS NOT NULL)`
	if writes[0].sql != wantInvoices || !reflect.DeepEqual(writes[0].args, []any{"person@example.test"}) {
		t.Errorf("invoices write = %q %v", writes[0].sql, writes[0].args)
	}
	wantPeople := `UPDATE "workspace"."people" SET "email" = NULL, "name" = NULL ` +
		`WHERE "email"::text = $1 AND "account" = $2 AND ("email" IS NOT NULL OR "name" IS NOT NULL)`
	if writes[1].sql != wantPeople || !reflect.DeepEqual(writes[1].args, []any{"person@example.test", "acct-42"}) {
		t.Errorf("people write = %q %v", writes[1].sql, writes[1].args)
	}
	want := []TableCount{{Table: "invoices", Rows: 2}, {Table: "people", Rows: 2}}
	if !reflect.DeepEqual(rep.Tables, want) {
		t.Errorf("tables = %+v, want %+v", rep.Tables, want)
	}
}

func TestSubjectFallbackNeverLogsAValue(t *testing.T) {
	e, hook := newTestEraser(fallbackDB(), fallbackRules())
	if _, err := e.SubjectFallback(context.Background(), "acct-42", "person@example.test"); err != nil {
		t.Fatalf("SubjectFallback: %v", err)
	}
	entries := hook.AllEntries()
	if len(entries) != 1 || entries[0].Data["op"] != "subject_fallback" {
		t.Fatalf("entries = %+v", entries)
	}
	line := entries[0].Message
	for _, v := range entries[0].Data {
		line += " " + toString(v)
	}
	if strings.Contains(line, "person@example.test") || strings.Contains(line, "acct-42") {
		t.Errorf("the log line carries a value: %s", line)
	}
}

func TestSubjectFallbackRefusesAnEmptyValueAndAMissingDatabase(t *testing.T) {
	e, _ := newTestEraser(fallbackDB(), fallbackRules())
	if _, err := e.SubjectFallback(context.Background(), "acct-42", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty value: err = %v, want ErrInvalid", err)
	}
	if _, err := New(nil, nil, "").SubjectFallback(context.Background(), "t", "v"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("no database: err = %v, want ErrUnavailable", err)
	}
}

func fallbackRule() spec.ErasureRule {
	return spec.ErasureRule{EraseSubject: "person.id", EraseSubjectFallback: "person.email"}
}

func TestHandleTopicUsesTheSubjectWhenItIsThere(t *testing.T) {
	db := fallbackDB()
	e, _ := newTestEraser(db, fallbackRules())
	body := map[string]any{"person": map[string]any{"id": "p-1", "email": "person@example.test"}}
	if err := e.HandleTopic(context.Background(), "acme", fallbackRule(), "acct-42", body); err != nil {
		t.Fatalf("HandleTopic: %v", err)
	}
	for _, w := range db.writes() {
		if !strings.Contains(w.sql, `"person_id"::text = $1`) || w.args[0] != "p-1" {
			t.Errorf("a present subject must erase by the subject column, not the fallback: %q %v", w.sql, w.args)
		}
	}
	if len(db.writes()) == 0 {
		t.Error("nothing was erased")
	}
}

func TestHandleTopicFallsBackWhenTheSubjectIsMissingOrEmpty(t *testing.T) {
	for name, person := range map[string]map[string]any{
		"missing": {"email": "person@example.test"},
		"empty":   {"id": "", "email": "person@example.test"},
	} {
		db := fallbackDB()
		e, _ := newTestEraser(db, fallbackRules())
		err := e.HandleTopic(context.Background(), "acme", fallbackRule(), "acct-42", map[string]any{"person": person})
		if err != nil {
			t.Fatalf("%s: HandleTopic: %v", name, err)
		}
		writes := db.writes()
		if len(writes) != 2 || writes[1].args[0] != "person@example.test" || !strings.Contains(writes[1].sql, `"email"::text = $1`) {
			t.Errorf("%s: writes = %+v, want the fallback column erased for the fallback value", name, writes)
		}
	}
}

func TestHandleTopicRefusesWhenNeitherTheSubjectNorTheFallbackIsThere(t *testing.T) {
	for name, body := range map[string]any{
		"neither":        map[string]any{"person": map[string]any{}},
		"empty fallback": map[string]any{"person": map[string]any{"email": ""}},
		"unusable":       map[string]any{"person": map[string]any{"email": true}},
	} {
		db := fallbackDB()
		e, _ := newTestEraser(db, fallbackRules())
		err := e.HandleTopic(context.Background(), "acme", fallbackRule(), "acct-42", body)
		if !errors.Is(err, ErrInvalid) || len(db.txs) != 0 {
			t.Errorf("%s: err=%v txs=%d, want ErrInvalid and no database work", name, err, len(db.txs))
		}
	}
}

func TestHandleTopicDoesNotFallBackOnASubjectItCannotUse(t *testing.T) {
	db := fallbackDB()
	e, _ := newTestEraser(db, fallbackRules())
	body := map[string]any{"person": map[string]any{"id": map[string]any{"a": 1}, "email": "person@example.test"}}
	err := e.HandleTopic(context.Background(), "acme", fallbackRule(), "acct-42", body)
	if !errors.Is(err, ErrInvalid) || len(db.txs) != 0 {
		t.Errorf("err=%v txs=%d, want ErrInvalid: a present but unusable subject is not a missing one", err, len(db.txs))
	}
}

func TestHandleTopicWithNoFallbackRuleStillRefusesAMissingSubject(t *testing.T) {
	db := fallbackDB()
	e, _ := newTestEraser(db, fallbackRules())
	rule := spec.ErasureRule{EraseSubject: "person.id"}
	body := map[string]any{"person": map[string]any{"email": "person@example.test"}}
	if err := e.HandleTopic(context.Background(), "acme", rule, "acct-42", body); !errors.Is(err, ErrInvalid) || len(db.txs) != 0 {
		t.Errorf("err=%v txs=%d, want ErrInvalid and no database work", err, len(db.txs))
	}
}
