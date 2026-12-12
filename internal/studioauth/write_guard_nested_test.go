package studioauth

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studiobootstrap"
)

// These pin that a nested write through the Studio proxy (POST /nested/v1/{table}) meets the same
// protected-column rules as a REST write, for the parent and for every child table it names.

var nestedManifest = &proxy.RouteManifest{Models: map[string]proxy.ModelMeta{
	"todo": {Children: []proxy.AppMCPChild{{
		Field: "items", Table: "todo_item", ForeignKey: []string{"todo_id"}, References: []string{"id"},
		Ops: []string{"create", "update", "delete"},
	}}},
	"todo_item": {},
}}

var nestedTables = map[string]studiobootstrap.TableProtection{
	"todo":      todoProtection,
	"todo_item": {Owners: []string{"created_by"}, Keys: []string{"id"}, KeyGenerated: true, Managed: []string{"created_at"}},
}

func nestedConfig(role string, manifest *proxy.RouteManifest) Config {
	cfg := guardConfig(role)
	cfg.WriteProtection = func(context.Context) (map[string]studiobootstrap.TableProtection, bool) {
		return nestedTables, true
	}
	cfg.Manifest = func(*http.Request) *proxy.RouteManifest { return manifest }
	return cfg
}

func sendNested(t *testing.T, up *guardUpstream, cfg Config, body string) int {
	t.Helper()
	return guardSendConfig(t, up, cfg, "", http.MethodPost, "/nested/v1/todo", body, func(*http.Request) {}).Code
}

func forwardedNested(t *testing.T, up *guardUpstream) map[string]json.RawMessage {
	t.Helper()
	w := up.writes()
	if len(w) != 1 {
		t.Fatalf("want one forwarded write, got %d (%v)", len(w), up.calls)
	}
	var call map[string]json.RawMessage
	if err := json.Unmarshal([]byte(w[0].body), &call); err != nil {
		t.Fatalf("forwarded body %q: %v", w[0].body, err)
	}
	return call
}

func TestNestedCreateGuardsTheParentAndEveryChild(t *testing.T) {
	up := &guardUpstream{}
	body := `{"op":"create","record":{"title":"x","created_by":"someone-else","created_at":"2001-01-01T00:00:00Z"},` +
		`"children":{"items":{"create":[{"name":"a","created_by":"x","created_at":"2001"},{"name":"b","id":"y"}]}}}`
	if code := sendNested(t, up, nestedConfig("editor", nestedManifest), body); code != http.StatusOK {
		t.Fatalf("got %d", code)
	}
	call := forwardedNested(t, up)
	var record map[string]any
	_ = json.Unmarshal(call["record"], &record)
	if record["created_by"] != guardCaller || record["created_at"] != nil || record["title"] != "x" {
		t.Errorf("parent not guarded: %v", record)
	}
	var children map[string]struct{ Create []map[string]any }
	_ = json.Unmarshal(call["children"], &children)
	rows := children["items"].Create
	if len(rows) != 2 {
		t.Fatalf("children: %v", children)
	}
	for _, row := range rows {
		if row["created_by"] != guardCaller || row["created_at"] != nil || row["id"] != nil {
			t.Errorf("child not guarded: %v", row)
		}
	}
}

func TestNestedUpdateRefusesAChangedProtectedColumnOnAChild(t *testing.T) {
	up := &guardUpstream{rows: `[{"created_by":"owner-1"}]`}
	body := `{"op":"update","key":{"id":"p1"},"record":{"title":"x"},` +
		`"children":{"items":{"update":[{"id":"c1","created_by":"someone-else"}]}}}`
	if code := sendNested(t, up, nestedConfig("editor", nestedManifest), body); code != http.StatusBadRequest {
		t.Fatalf("got %d", code)
	}
	if len(up.writes()) != 0 {
		t.Errorf("a refused write was forwarded: %v", up.calls)
	}
}

func TestNestedUpdateRefusesAChangedProtectedColumnOnTheParent(t *testing.T) {
	up := &guardUpstream{rows: `[{"created_by":"owner-1"}]`}
	body := `{"op":"update","key":{"id":"p1"},"record":{"created_by":"someone-else"},"children":{"items":{"delete":[{"id":"c1"}]}}}`
	if code := sendNested(t, up, nestedConfig("editor", nestedManifest), body); code != http.StatusBadRequest {
		t.Fatalf("got %d", code)
	}
	if len(up.writes()) != 0 {
		t.Errorf("a refused write was forwarded: %v", up.calls)
	}
}

func TestNestedUpdatePassesAnUnchangedProtectedColumn(t *testing.T) {
	up := &guardUpstream{rows: `[{"created_by":"owner-1","id":"c1"}]`}
	body := `{"op":"update","key":{"id":"p1"},"record":{"title":"x"},` +
		`"children":{"items":{"update":[{"id":"c1","created_by":"owner-1","name":"n"}]}}}`
	if code := sendNested(t, up, nestedConfig("editor", nestedManifest), body); code != http.StatusOK {
		t.Fatalf("got %d", code)
	}
}

func TestNestedRefusesWhatItCannotResolve(t *testing.T) {
	cases := map[string]struct {
		manifest *proxy.RouteManifest
		body     string
	}{
		"no manifest":      {nil, `{"op":"create","record":{},"children":{"items":{"create":[{}]}}}`},
		"unknown relation": {nestedManifest, `{"op":"create","record":{},"children":{"nope":{"create":[{}]}}}`},
		"unknown child table": {&proxy.RouteManifest{Models: map[string]proxy.ModelMeta{
			"todo": nestedManifest.Models["todo"],
		}}, `{"op":"create","record":{},"children":{"items":{"create":[{}]}}}`},
		"not an object": {nestedManifest, `[1]`},
	}
	for name, c := range cases {
		up := &guardUpstream{}
		if code := sendNested(t, up, nestedConfig("editor", c.manifest), c.body); code < 400 {
			t.Errorf("%s: got %d", name, code)
		}
		if len(up.writes()) != 0 {
			t.Errorf("%s: forwarded %v", name, up.calls)
		}
	}
}

func TestNestedIsRefusedForARoleThatCannotWrite(t *testing.T) {
	up := &guardUpstream{}
	body := `{"op":"create","record":{},"children":{"items":{"create":[{}]}}}`
	if code := sendNested(t, up, nestedConfig("viewer", nestedManifest), body); code != http.StatusForbidden {
		t.Fatalf("got %d", code)
	}
}

// A has-one child has no key of its own to name: the row an update means is the one the parent's key
// points at, so the guard reads that row, and holds a protected column on it as it holds one on a list child.
var detailManifest = &proxy.RouteManifest{Models: map[string]proxy.ModelMeta{
	"todo": {Children: []proxy.AppMCPChild{{
		Field: "detail", Kind: proxy.ChildHasOne, Table: "todo_detail", ForeignKey: []string{"id"}, References: []string{"id"},
		Ops: []string{"create", "update"}, Max: 1,
	}}},
	"todo_detail": {},
}}

func detailConfig(role string) Config {
	cfg := nestedConfig(role, detailManifest)
	cfg.WriteProtection = func(context.Context) (map[string]studiobootstrap.TableProtection, bool) {
		return map[string]studiobootstrap.TableProtection{
			"todo":        todoProtection,
			"todo_detail": {Owners: []string{"created_by"}, Keys: []string{"id"}, Managed: []string{"created_at"}},
		}, true
	}
	return cfg
}

func TestNestedHasOneUpdateRefusesAChangedProtectedColumn(t *testing.T) {
	up := &guardUpstream{rows: `[{"created_by":"owner-1"}]`}
	body := `{"op":"update","key":{"id":"p1"},"children":{"detail":{"update":[{"created_by":"someone-else"}]}}}`
	if code := sendNested(t, up, detailConfig("editor"), body); code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", code)
	}
	if len(up.writes()) != 0 {
		t.Errorf("a refused write was forwarded: %v", up.calls)
	}
}

func TestNestedHasOneUpdateReadsTheRowTheParentsKeyPointsAt(t *testing.T) {
	up := &guardUpstream{rows: `[{"created_by":"owner-1"}]`}
	body := `{"op":"update","key":{"id":"p1"},"children":{"detail":{"update":[{"created_by":"owner-1","notes":"n"}]}}}`
	if code := sendNested(t, up, detailConfig("editor"), body); code != http.StatusOK {
		t.Fatalf("got %d, want the unchanged column to pass", code)
	}
	var read string
	for _, c := range up.calls {
		if c.method == http.MethodGet && strings.Contains(c.path, "todo_detail") {
			read = c.query
		}
	}
	if !strings.Contains(read, "id=eq.p1") {
		t.Errorf("the detail was read with %q, want a filter on the parent's key id=eq.p1", read)
	}
}

func TestNestedHasOneCreateTakesTheCallerAsOwner(t *testing.T) {
	up := &guardUpstream{}
	body := `{"op":"create","record":{"title":"x"},"children":{"detail":{"create":[{"created_by":"someone-else","notes":"n"}]}}}`
	if code := sendNested(t, up, detailConfig("editor"), body); code != http.StatusOK {
		t.Fatalf("got %d", code)
	}
	var children map[string]struct{ Create []map[string]any }
	_ = json.Unmarshal(forwardedNested(t, up)["children"], &children)
	if rows := children["detail"].Create; len(rows) != 1 || rows[0]["created_by"] != guardCaller {
		t.Errorf("detail rows = %v, want the caller as owner", rows)
	}
}

// The route reads a body's keys without regard to case; the guard reads them exactly. A key that is not
// spelled as the contract spells it is refused here too, so the guard never forwards a body it did not read.
func TestNestedRefusesAKeyInTheWrongCase(t *testing.T) {
	for name, body := range map[string]string{
		"RECORD":   `{"op":"create","RECORD":{"created_by":"someone-else"},"children":{"items":{"create":[{}]}}}`,
		"Children": `{"op":"create","record":{},"Children":{"items":{"create":[{"created_by":"x"}]}}}`,
		"CREATE":   `{"op":"create","record":{},"children":{"items":{"CREATE":[{"created_by":"x"}]}}}`,
		"UPDATE":   `{"op":"update","key":{"id":"p1"},"children":{"items":{"UPDATE":[{"id":"c1","created_by":"x"}]}}}`,
		"stranger": `{"op":"create","record":{},"extra":true,"children":{"items":{"create":[{}]}}}`,
		"a list":   `{"op":"create","record":{},"children":{"items":{"create":[{}],"upsert":[{}]}}}`,
	} {
		up := &guardUpstream{rows: `[{"created_by":"owner-1"}]`}
		if code := sendNested(t, up, nestedConfig("editor", nestedManifest), body); code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", name, code)
		}
		if len(up.writes()) != 0 {
			t.Errorf("%s: forwarded %v", name, up.calls)
		}
	}
}

// A body the guard cannot read as a nested write is refused before anything is forwarded.
func TestNestedRefusesABodyItCannotRead(t *testing.T) {
	for name, c := range map[string]struct {
		cfg  Config
		body string
	}{
		"a record that is not an object": {nestedConfig("editor", nestedManifest), `{"op":"create","record":[1]}`},
		"an update with no key":          {nestedConfig("editor", nestedManifest), `{"op":"update","record":{"title":"x"}}`},
		"an operation it does not know":  {nestedConfig("editor", nestedManifest), `{"op":"delete","record":{}}`},
		"children that are not lists":    {nestedConfig("editor", nestedManifest), `{"op":"create","record":{},"children":[1]}`},
		"a child update with no key": {nestedConfig("editor", nestedManifest),
			`{"op":"update","key":{"id":"p1"},"children":{"items":{"update":[{"name":"n"}]}}}`},
		"a detail update with no parent key": {detailConfig("editor"),
			`{"op":"update","key":{"other":"p1"},"children":{"detail":{"update":[{"notes":"n"}]}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			up := &guardUpstream{rows: `[{"created_by":"owner-1"}]`}
			if code := sendNested(t, up, c.cfg, c.body); code != http.StatusBadRequest {
				t.Errorf("got %d, want 400", code)
			}
			if len(up.writes()) != 0 {
				t.Errorf("forwarded %v", up.calls)
			}
		})
	}
}

// A call with no children, and tables with nothing to protect, pass through as they were sent.
func TestNestedPassesWhatHasNothingToGuard(t *testing.T) {
	childOpen := nestedConfig("editor", nestedManifest)
	childOpen.WriteProtection = func(context.Context) (map[string]studiobootstrap.TableProtection, bool) {
		return map[string]studiobootstrap.TableProtection{"todo": todoProtection}, true
	}
	allOpen := nestedConfig("editor", nestedManifest)
	allOpen.WriteProtection = func(context.Context) (map[string]studiobootstrap.TableProtection, bool) {
		return map[string]studiobootstrap.TableProtection{}, true
	}
	for name, c := range map[string]struct {
		cfg  Config
		body string
	}{
		"no children":           {nestedConfig("editor", nestedManifest), `{"op":"create","record":{"title":"x"}}`},
		"an unprotected child":  {childOpen, `{"op":"create","record":{},"children":{"items":{"create":[{"created_by":"x"}]}}}`},
		"an unprotected parent": {allOpen, `{"op":"create","record":{"created_by":"x"},"children":{"items":{"create":[{}]}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			up := &guardUpstream{}
			if code := sendNested(t, up, c.cfg, c.body); code != http.StatusOK {
				t.Fatalf("got %d, want 200", code)
			}
			if len(up.writes()) != 1 {
				t.Errorf("want the write forwarded once, got %v", up.calls)
			}
		})
	}
}
