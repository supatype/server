package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
)

func TestHandleTopicEraseSubjectReadsTheSubjectFromTheBody(t *testing.T) {
	db := subjectDB()
	e, _ := newTestEraser(db, accountRules())
	body := map[string]any{"customer": map[string]any{"id": "1234"}}
	err := e.HandleTopic(context.Background(), "acme", spec.ErasureRule{EraseSubject: "customer.id"}, "account.test", body)
	if err != nil {
		t.Fatalf("HandleTopic: %v", err)
	}
	writes := db.writes()
	if len(writes) != 2 || !reflect.DeepEqual(writes[0].args, []any{"1234", "account.test"}) {
		t.Errorf("writes = %+v, want the customers update for subject 1234 in tenant account.test", writes)
	}
}

func TestHandleTopicReadsASubjectWrittenAsANumber(t *testing.T) {
	for name, v := range map[string]any{
		"json.Number": json.Number("1234"),
		"float64":     float64(1234),
		"int":         1234,
		"int64":       int64(1234),
		"string":      "1234",
	} {
		db := subjectDB()
		e, _ := newTestEraser(db, accountRules())
		err := e.HandleTopic(context.Background(), "acme", spec.ErasureRule{EraseSubject: "id"}, "t", map[string]any{"id": v})
		if err != nil || db.writes()[0].args[0] != "1234" {
			t.Errorf("%s: err=%v writes=%+v", name, err, db.writes())
		}
	}
}

func TestHandleTopicRefusesASubjectItCannotUse(t *testing.T) {
	for name, body := range map[string]any{
		"missing":      map[string]any{},
		"empty":        map[string]any{"id": ""},
		"a fraction":   map[string]any{"id": 1.5},
		"a bool":       map[string]any{"id": true},
		"an object":    map[string]any{"id": map[string]any{"a": 1}},
		"not an event": "just text",
	} {
		db := subjectDB()
		e, _ := newTestEraser(db, accountRules())
		err := e.HandleTopic(context.Background(), "acme", spec.ErasureRule{EraseSubject: "id"}, "t", body)
		if !errors.Is(err, ErrInvalid) || len(db.txs) != 0 {
			t.Errorf("%s: err=%v txs=%d, want ErrInvalid and no database work", name, err, len(db.txs))
		}
	}
}

func TestHandleTopicEraseTenantDeletesTheTenantAndItsIntegrationRows(t *testing.T) {
	db := tenantDB()
	e, _ := newTestEraser(db, tenantRules())
	if err := e.HandleTopic(context.Background(), "acme", spec.ErasureRule{EraseTenant: true}, "account.test", nil); err != nil {
		t.Fatalf("HandleTopic: %v", err)
	}
	var sawEvents bool
	for _, w := range db.writes() {
		if strings.Contains(w.sql, `"integrations"."events"`) && reflect.DeepEqual(w.args, []any{"acme", "account.test"}) {
			sawEvents = true
		}
	}
	if !sawEvents {
		t.Errorf("the tenant's events were not deleted for integration acme: %+v", db.writes())
	}
}

func TestHandleTopicEraseTenantRefusesAnEmptyTenant(t *testing.T) {
	e, _ := newTestEraser(tenantDB(), tenantRules())
	if err := e.HandleTopic(context.Background(), "acme", spec.ErasureRule{EraseTenant: true}, "", nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("err = %v, want ErrInvalid", err)
	}
}

func TestHandleTopicRemoveConnectionMarksItRemovedAndClearsBothSecrets(t *testing.T) {
	db := &fakeDB{script: script{exec: func(stmt) (int64, error) { return 1, nil }}}
	e, hook := newTestEraser(db, nil)
	if err := e.HandleTopic(context.Background(), "acme", spec.ErasureRule{RemoveConnection: true}, "account.test", nil); err != nil {
		t.Fatalf("HandleTopic: %v", err)
	}
	writes := db.writes()
	if len(writes) != 1 || !reflect.DeepEqual(writes[0].args, []any{"acme", "account.test"}) {
		t.Fatalf("writes = %+v", writes)
	}
	for _, part := range []string{
		`UPDATE "integrations"."connections"`, "state = 'removed'", "key_sealed = NULL", "renewal_sealed = NULL",
		"key_expires_at = NULL", "renewal_expires_at = NULL", "state <> 'removed'",
	} {
		if !strings.Contains(writes[0].sql, part) {
			t.Errorf("the update lacks %q: %s", part, writes[0].sql)
		}
	}
	if strings.Contains(writes[0].sql, "DELETE") || !db.txs[0].committed {
		t.Errorf("the row must be kept (data stays until the tenant erase) and the change committed")
	}
	if len(hook.AllEntries()) != 1 {
		t.Errorf("log entries = %d, want 1", len(hook.AllEntries()))
	}
}

func TestHandleTopicRemoveConnectionToleratesAMissingTableAndReportsFailures(t *testing.T) {
	db := &fakeDB{script: script{queryRow: func(stmt) ([]any, error) { return []any{false}, nil }}}
	e, _ := newTestEraser(db, nil)
	if err := e.HandleTopic(context.Background(), "acme", spec.ErasureRule{RemoveConnection: true}, "t", nil); err != nil || len(db.writes()) != 0 {
		t.Errorf("missing table: err=%v writes=%d", err, len(db.writes()))
	}
	db = &fakeDB{script: script{exec: func(stmt) (int64, error) { return 0, errors.New("disk full") }}}
	e, _ = newTestEraser(db, nil)
	if err := e.HandleTopic(context.Background(), "acme", spec.ErasureRule{RemoveConnection: true}, "t", nil); err == nil || !strings.Contains(err.Error(), "remove connection") {
		t.Errorf("exec failure: err = %v", err)
	}
	if err := New(nil, nil, "").HandleTopic(context.Background(), "acme", spec.ErasureRule{RemoveConnection: true}, "t", nil); !errors.Is(err, ErrUnavailable) {
		t.Errorf("no database: err = %v", err)
	}
}

func TestHandleTopicWithNoOperationIsInvalid(t *testing.T) {
	e, _ := newTestEraser(subjectDB(), accountRules())
	if err := e.HandleTopic(context.Background(), "acme", spec.ErasureRule{}, "t", nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("err = %v, want ErrInvalid", err)
	}
}

func TestHandleTopicPassesADatabaseFailureThrough(t *testing.T) {
	db := subjectDB()
	db.script.beginErr = errors.New("no connection")
	e, _ := newTestEraser(db, accountRules())
	err := e.HandleTopic(context.Background(), "acme", spec.ErasureRule{EraseSubject: "id"}, "t", map[string]any{"id": "1"})
	if err == nil || errors.Is(err, ErrInvalid) {
		t.Errorf("err = %v, want a failure that is not ErrInvalid, so the processor retries it", err)
	}
}
