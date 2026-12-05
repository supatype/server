package txwrite

import (
	"encoding/json"
	"net/http"
	"testing"
)

func deletePlan(row Row) Plan {
	return Plan{Steps: []Step{{Table: postsTable(), Op: OpDelete, Rows: []Row{row}}}}
}

func TestADeleteIsAPlanWhenItNamesARowAndWritesNothing(t *testing.T) {
	if err := deletePlan(Row{Match: map[string]string{"id": "1"}}).validate(); err != nil {
		t.Errorf("a delete that names its row: %v", err)
	}
	for name, row := range map[string]Row{
		"no match":    {},
		"with fields": {Match: map[string]string{"id": "1"}, Fields: map[string]json.RawMessage{"title": json.RawMessage(`"x"`)}},
		"with a from": {Match: map[string]string{"id": "1"}, From: map[string]Ref{"id": {}}},
	} {
		if e := answer(t, deletePlan(row).validate()); e.Status != http.StatusBadRequest || e.Code != CodeInvalidInput {
			t.Errorf("%s: %+v, want 400 invalid_input", name, e)
		}
	}
}

func TestADeleteIsDeleteToHooksAndToTheDatabase(t *testing.T) {
	if got := httpMethod(OpDelete); got != http.MethodDelete {
		t.Errorf("method = %s, want DELETE", got)
	}
	if got := hookOp(OpDelete); got != "delete" {
		t.Errorf("hook operation = %s, want delete", got)
	}
	sql, args := deleteSQL(postsTable(), map[string]string{"id": "7"}, `"id"`)
	if want := `WITH w AS (DELETE FROM "posts" WHERE "id" = $1::text::uuid RETURNING "id") SELECT pg_catalog.to_jsonb(w)::text FROM w`; sql != want || len(args) != 1 {
		t.Errorf("sql = %s (%v)", sql, args)
	}
}

func TestAHookMayNotChangeAColumnTakenFromAnotherRow(t *testing.T) {
	row := Row{Path: "fields.create[1]", From: map[string]Ref{"id": {}},
		Fields: map[string]json.RawMessage{"id": json.RawMessage(`5`), "title": json.RawMessage(`"x"`)}}
	same := map[string]json.RawMessage{"id": json.RawMessage(`"5"`), "title": json.RawMessage(`"y"`)}
	if err := checkFixed(row, same); err != nil {
		t.Errorf("a hook that kept the value (as text) and changed another column: %v", err)
	}
	for name, fields := range map[string]map[string]json.RawMessage{
		"changed": {"id": json.RawMessage(`6`)},
		"dropped": {"title": json.RawMessage(`"y"`)},
		"nulled":  {"id": json.RawMessage(`null`)},
	} {
		e := answer(t, checkFixed(row, fields))
		if e.Status != http.StatusBadGateway || e.Code != CodeHookInvalid || e.Path != row.Path {
			t.Errorf("%s: %+v, want 502 hook_invalid at the row's path", name, e)
		}
	}
}

func TestALockGuardRefusesAMatchThatNamesNothingOrAMissingColumn(t *testing.T) {
	for name, match := range map[string]map[string]string{"empty": {}, "unknown": {"nope": "1"}} {
		if e := answer(t, checkMatch(postsTable(), match)); e.Code != CodeInvalidInput {
			t.Errorf("%s: %+v, want invalid_input", name, e)
		}
	}
}

func TestAHookMayNotMoveAPinnedColumn(t *testing.T) {
	insert := Row{Path: "fields.create[0]", Pinned: map[string]string{"iface_id": "7"},
		Fields: map[string]json.RawMessage{"iface_id": json.RawMessage(`"7"`), "name": json.RawMessage(`"x"`)}}
	patch := Row{Path: "fields.update[0]", Pinned: map[string]string{"iface_id": "7"},
		Fields: map[string]json.RawMessage{"name": json.RawMessage(`"x"`)}}
	for name, c := range map[string]struct {
		row    Row
		fields map[string]json.RawMessage
		ok     bool
	}{
		"insert repeats the value as a number": {insert, map[string]json.RawMessage{"iface_id": json.RawMessage(`7`)}, true},
		"insert changes another column":        {insert, map[string]json.RawMessage{"iface_id": json.RawMessage(`"7"`), "name": json.RawMessage(`"y"`)}, true},
		"insert moves it":                      {insert, map[string]json.RawMessage{"iface_id": json.RawMessage(`"8"`)}, false},
		"insert drops it":                      {insert, map[string]json.RawMessage{"name": json.RawMessage(`"y"`)}, false},
		"insert nulls it":                      {insert, map[string]json.RawMessage{"iface_id": json.RawMessage(`null`)}, false},
		"patch leaves it out":                  {patch, map[string]json.RawMessage{"name": json.RawMessage(`"y"`)}, true},
		"patch adds it with its value":         {patch, map[string]json.RawMessage{"iface_id": json.RawMessage(`"7"`)}, true},
		"patch adds another value":             {patch, map[string]json.RawMessage{"iface_id": json.RawMessage(`"8"`)}, false},
	} {
		err := checkFixed(c.row, c.fields)
		if c.ok {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if e := answer(t, err); e.Status != http.StatusBadGateway || e.Code != CodeHookInvalid || e.Path != c.row.Path {
			t.Errorf("%s: %+v, want 502 hook_invalid at the row's path", name, e)
		}
	}
}

func TestARowErrorNamesTheRecordAndThePathOfTheRow(t *testing.T) {
	var ex Executor
	row := Row{Key: "k1", Path: "records[3]"}
	for name, err := range map[string]error{"not found": errNotFound(""), "forbidden": errForbidden("")} {
		e := ex.mapRowErr(err, row, nil)
		if e.Key != "k1" || e.Path != "records[3]" {
			t.Errorf("%s: key %q path %q, want k1 and records[3]", name, e.Key, e.Path)
		}
	}
	if e := ex.mapRowErr(errNotFound("kept"), row, nil); e.Path != "kept" {
		t.Errorf("a path the error already named was replaced: %q", e.Path)
	}
}
