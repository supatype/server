package gateway

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// The nested route end to end against the supatype Postgres image (see appmcp_bulk_live_test.go for
// how these are gated): an interface and its fields, each field visible to whoever owns its interface.

func newLiveNested(t *testing.T) *liveDB {
	return newLiveDB(t, "gwn", func(s string) []string {
		return []string{
			fmt.Sprintf(`create table %s.interface (
				id uuid primary key default gen_random_uuid(), owner uuid not null default auth.uid(), name text)`, s),
			fmt.Sprintf(`create table %s.interface_field (
				id uuid primary key default gen_random_uuid(),
				interface_id uuid not null references %s.interface (id) on delete cascade, name text, type text)`, s, s),
			fmt.Sprintf(`alter table %s.interface enable row level security`, s),
			fmt.Sprintf(`alter table %s.interface_field enable row level security`, s),
			fmt.Sprintf(`create policy own on %s.interface using (owner = auth.uid()) with check (owner = auth.uid())`, s),
			fmt.Sprintf(`create policy own on %s.interface_field using (exists (
				select 1 from %s.interface i where i.id = interface_id and i.owner = auth.uid()))`, s, s),
			fmt.Sprintf(`grant select, insert, update, delete on %s.interface, %s.interface_field to authenticated`, s, s),
		}
	}, func(s string) *proxy.RouteManifest {
		return &proxy.RouteManifest{
			Schema:   s,
			Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceFunctions: true, proxy.ServiceRealtime: true}),
			MCPApp: nestedAppMCP(func(p, c *proxy.AppMCPModel) {
				p.Schema, c.Schema, p.Children[0].Schema = s, s, s
			}),
		}
	})
}

func (l *liveDB) nested(body string) (int, map[string]any) {
	l.t.Helper()
	token := signApp(l.t, appClaims(withClaim("sub", aliceUser)))
	rec := l.rig.do(http.MethodPost, "/app-mcp/nested/interface", proven(token, testMCPKey, body))
	return rec.Code, bodyOf(rec.Body.Bytes())
}

// fieldsOf is the fields relation's lists in a nested answer.
func fieldsOf(t *testing.T, body map[string]any) map[string][]any {
	t.Helper()
	children, _ := body["children"].(map[string]any)
	fields, ok := children["fields"].(map[string]any)
	if !ok {
		t.Fatalf("answer has no fields: %v", body)
	}
	out := map[string][]any{}
	for _, kind := range []string{"created", "updated", "deleted"} {
		out[kind], _ = fields[kind].([]any)
	}
	return out
}

// A create writes the parent and its children in one call, each child linked to the new parent.
func TestLiveNestedCreateWritesTheParentAndItsChildren(t *testing.T) {
	l := newLiveNested(t)
	status, body := l.nested(`{"op":"create","record":{"name":"Shop"},"children":{"fields":{"create":[{"name":"sku","type":"text"},{"name":"qty","type":"int"}]}}}`)
	if status != http.StatusOK {
		t.Fatalf("create: %d %v", status, body)
	}
	rec, _ := body["record"].(map[string]any)
	id, _ := rec["id"].(string)
	if id == "" || rec["name"] != "Shop" {
		t.Fatalf("record = %v", body["record"])
	}
	if got := fieldsOf(t, body); len(got["created"]) != 2 {
		t.Errorf("created = %v, want 2", got["created"])
	}
	if n := l.scalar(fmt.Sprintf(`select count(*) from %s.interface_field where interface_id = '%s'`, l.schema, id)); n != "2" {
		t.Errorf("fields linked to the parent = %s, want 2", n)
	}
}

// An update creates, updates and deletes children of the parent it names, in the one transaction.
func TestLiveNestedUpdateCreatesUpdatesAndDeletesChildren(t *testing.T) {
	l := newLiveNested(t)
	_, body := l.nested(`{"op":"create","record":{"name":"Shop"},"children":{"fields":{"create":[{"name":"a"},{"name":"b"}]}}}`)
	id := body["record"].(map[string]any)["id"].(string)
	created := fieldsOf(t, body)["created"]
	if len(created) != 2 {
		t.Fatalf("setup created = %v", created)
	}
	first := created[0].(map[string]any)["id"].(string)
	second := created[1].(map[string]any)["id"].(string)

	status, body := l.nested(fmt.Sprintf(`{"op":"update","key":{"id":%q},"children":{"fields":{
		"create":[{"name":"c"}],"update":[{"id":%q,"name":"a2"}],"delete":[{"id":%q}]}}}`, id, first, second))
	if status != http.StatusOK {
		t.Fatalf("update: %d %v", status, body)
	}
	got := fieldsOf(t, body)
	if len(got["created"]) != 1 || len(got["updated"]) != 1 || len(got["deleted"]) != 1 {
		t.Errorf("answer = %v, want one of each", got)
	}
	names := l.scalar(fmt.Sprintf(`select string_agg(name, ',' order by name) from %s.interface_field where interface_id = '%s'`, l.schema, id))
	if names != "a2,c" {
		t.Errorf("fields = %s, want a2,c", names)
	}
}

// An update of a parent the caller cannot see is refused as not found, and none of its children are
// written.
func TestLiveNestedUpdateOfAnUnseenParentIsNotFound(t *testing.T) {
	l := newLiveNested(t)
	status, body := l.nested(`{"op":"update","key":{"id":"6f1c0000-0000-0000-0000-000000000009"},"children":{"fields":{"create":[{"name":"c"}]}}}`)
	if status != http.StatusNotFound {
		t.Fatalf("answer %d %v, want 404", status, body)
	}
	if n := l.scalar(fmt.Sprintf(`select count(*) from %s.interface_field`, l.schema)); n != "0" {
		t.Errorf("fields = %s, want none written", n)
	}
}
