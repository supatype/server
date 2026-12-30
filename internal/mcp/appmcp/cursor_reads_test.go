package appmcp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// outputSchemaProblem is why an answer does not match the output schema _list declares for m, or
// empty when it does.
func outputSchemaProblem(t *testing.T, m Model, out map[string]any) string {
	t.Helper()
	declared, err := json.Marshal(listOutputSchema(m))
	if err != nil {
		t.Fatal(err)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(declared, &s); err != nil {
		t.Fatal(err)
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var instance any
	if err := json.Unmarshal(answer, &instance); err != nil {
		t.Fatal(err)
	}
	if err := resolved.Validate(instance); err != nil {
		return fmt.Sprintf("answer %.300s: %v", answer, err)
	}
	return ""
}

func validateAgainstOutput(t *testing.T, m Model, out map[string]any) {
	t.Helper()
	if p := outputSchemaProblem(t, m, out); p != "" {
		t.Errorf("answer does not match the declared output schema: %s", p)
	}
}

// bigTasks fills tb with n tasks whose titles are size bytes.
func bigTasks(tb *memTable, n, size int) {
	for i := range n {
		tb.add(map[string]any{
			"id": fmt.Sprintf("t%03d", i), "title": strings.Repeat("x", size), "status": "open", "points": 1,
		})
	}
}

// The answers a _list really gives all match the schema it declares: a first page with the implicit
// order, a cursor page, a page with the order named, an offset page, a cut page, a list that cannot
// be continued, and the last page.
func TestRealListAnswersMatchTheDeclaredOutputSchema(t *testing.T) {
	task := modelNamed(t, "Task")
	tb := newTable(t, taskKinds())
	seedTasks(tb, 5)
	ts, _ := cursorTools(tb)
	first, err := listAs(ts, testCaller, task, listCall{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if first["order"] != "id.asc" {
		t.Fatalf("the no-order answer did not say its order: %v", first["order"])
	}
	next, err := listAs(ts, testCaller, task, listCall{Limit: 2, Cursor: nextOf(first)})
	if err != nil {
		t.Fatal(err)
	}
	named, _ := listAs(ts, testCaller, task, listCall{Limit: 2, Order: "points.desc"})
	off := 1
	offset, _ := listAs(ts, testCaller, task, listCall{Limit: 2, Offset: &off})
	if _, has := offset["nextCursor"]; has {
		t.Errorf("an offset answer carries nextCursor: %v", offset)
	}
	last, _ := listAs(ts, testCaller, task, listCall{Limit: 5})
	nulls := newTable(t, taskKinds())
	nulls.add(map[string]any{"id": nil, "title": "a", "status": "open", "points": 1})
	nulls.add(map[string]any{"id": nil, "title": "b", "status": "open", "points": 1})
	nts, _ := cursorTools(nulls)
	unpageable, _ := listAs(nts, testCaller, task, listCall{Limit: 1})
	if unpageable["note"] == nil {
		t.Fatal("the unpageable list gave no note")
	}
	big := newTable(t, taskKinds())
	bigTasks(big, 60, 3000)
	bts, _ := cursorTools(big)
	cut, _ := listAs(bts, testCaller, task, listCall{Limit: 60})
	if cut["truncated"] != true {
		t.Fatal("the big list was not cut")
	}
	for name, out := range map[string]map[string]any{
		"first page": first, "cursor page": next, "order named": named, "offset": offset,
		"last page": last, "unpageable": unpageable, "truncated": cut,
	} {
		t.Run(name, func(t *testing.T) { validateAgainstOutput(t, task, out) })
	}
}

// A schema check that cannot fail proves nothing: answers that break the declared schema are refused.
func TestTheOutputSchemaCheckRefusesAnAnswerThatDoesNotMatch(t *testing.T) {
	task := modelNamed(t, "Task")
	for name, bad := range map[string]map[string]any{
		"a row of the wrong type": {"records": []json.RawMessage{json.RawMessage(`{"points":"x"}`)}},
		"no records":              {"nextCursor": nil},
		"a number cursor":         {"records": []json.RawMessage{}, "nextCursor": 7},
	} {
		if outputSchemaProblem(t, task, bad) == "" {
			t.Errorf("%s passed the declared output schema", name)
		}
	}
}

// When the answer is cut to fit the cap during cursor paging, nextCursor points after the last record
// actually returned, so walking the cursor loses nothing (contract section 8.2).
func TestACutPageMintsItsCursorFromTheLastRecordKept(t *testing.T) {
	task := modelNamed(t, "Task")
	tb := newTable(t, taskKinds())
	bigTasks(tb, 60, 3000)
	ts, _ := cursorTools(tb)
	out, err := listAs(ts, testCaller, task, listCall{Limit: 60})
	if err != nil {
		t.Fatal(err)
	}
	ids := idsOf(t, out, "id")
	if len(ids) == 0 || len(ids) >= 60 || out["truncated"] != true {
		t.Fatalf("kept %d of 60, truncated %v", len(ids), out["truncated"])
	}
	if note, _ := out["note"].(string); note != truncatedNote {
		t.Errorf("note = %q", note)
	}
	body, _ := json.Marshal(out)
	if len(body) > maxOutputBytes {
		t.Errorf("answer is %d bytes, over the cap", len(body))
	}
	page2, err := listAs(ts, testCaller, task, listCall{Limit: 60, Cursor: nextOf(out)})
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("t%03d", len(ids))
	if got := idsOf(t, page2, "id"); len(got) == 0 || got[0] != want {
		t.Errorf("the next page starts at %v, want %s straight after the %d records kept", got, want, len(ids))
	}
}

// titleSizeFitting is the largest title length at which n tasks fit the cap with nextCursor null, so
// that a real cursor will not.
func titleSizeFitting(t *testing.T, n int) int {
	t.Helper()
	size := func(l int) int {
		tb := newTable(t, taskKinds())
		bigTasks(tb, 1, l)
		rec, _ := json.Marshal(tb.rows[0])
		return envelopeSize(map[string]any{"nextCursor": nil, "order": "id.asc"}, n, n*len(rec))
	}
	l := maxOutputBytes / n
	for size(l) > maxOutputBytes {
		l--
	}
	for size(l+1) <= maxOutputBytes {
		l++
	}
	return l
}

// A cursor is part of the answer, so when it tips a full page over the cap a record more is dropped
// and the cursor is minted from the new last record.
func TestACursorThatTipsTheAnswerOverTheCapDropsOneMoreRecord(t *testing.T) {
	task := modelNamed(t, "Task")
	tb := newTable(t, taskKinds())
	bigTasks(tb, 3, titleSizeFitting(t, 2))
	ts, _ := cursorTools(tb)
	out, err := listAs(ts, testCaller, task, listCall{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if ids := idsOf(t, out, "id"); !slices.Equal(ids, []string{"t000"}) {
		t.Fatalf("kept %v, want only t000", ids)
	}
	body, _ := json.Marshal(out)
	if len(body) > maxOutputBytes || out["truncated"] != true || nextOf(out) == "" {
		t.Errorf("answer %d bytes truncated %v cursor %q", len(body), out["truncated"], nextOf(out))
	}
	page2, _ := listAs(ts, testCaller, task, listCall{Limit: 2, Cursor: nextOf(out)})
	if ids := idsOf(t, page2, "id"); len(ids) == 0 || ids[0] != "t001" {
		t.Errorf("the next page starts at %v, want t001", ids)
	}
	validateAgainstOutput(t, task, out)
}

// When even one record plus its cursor is over the cap there is nothing to point a cursor after, and
// the note says so after the truncation sentence.
func TestAPageWhoseOnlyRecordLeavesNoRoomForACursorSaysSo(t *testing.T) {
	task := modelNamed(t, "Task")
	tb := newTable(t, taskKinds())
	bigTasks(tb, 2, titleSizeFitting(t, 1))
	ts, _ := cursorTools(tb)
	out, err := listAs(ts, testCaller, task, listCall{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	note, _ := out["note"].(string)
	if len(out["records"].([]json.RawMessage)) != 0 || out["nextCursor"] != nil ||
		!strings.HasPrefix(note, truncatedNote+" More records exist") || !strings.Contains(note, "no record fits") {
		t.Errorf("records %v nextCursor %v note %q", out["records"], out["nextCursor"], note)
	}
	validateAgainstOutput(t, task, out)
}

// A cut page that also cannot be continued by cursor has both sentences in the one note.
func TestACutListThatCannotBeCursoredHasBothSentencesInOneNote(t *testing.T) {
	task := modelNamed(t, "Task")
	parts := make([]string, 60)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"id":null,"title":"%s"}`, strings.Repeat("x", 3000))
	}
	up, _ := rows(200, "["+strings.Join(parts, ",")+"]")
	ts, _ := cursorTools(up)
	out, err := listAs(ts, testCaller, task, listCall{Limit: 59})
	if err != nil {
		t.Fatal(err)
	}
	note, _ := out["note"].(string)
	if out["truncated"] != true || !strings.HasPrefix(note, truncatedNote+" ") ||
		!strings.Contains(note, "cannot be continued with a cursor") || out["nextCursor"] != nil {
		t.Errorf("truncated %v note %q nextCursor %v", out["truncated"], note, out["nextCursor"])
	}
	validateAgainstOutput(t, task, out)
}

func TestAddNoteKeepsASentenceOnce(t *testing.T) {
	out := map[string]any{}
	addNote(out, "a.")
	addNote(out, "b.")
	addNote(out, "a.")
	if out["note"] != "a. b." {
		t.Errorf("note = %q", out["note"])
	}
}
