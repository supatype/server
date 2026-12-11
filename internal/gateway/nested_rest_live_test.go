package gateway

import (
	"fmt"
	"net/http"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/proxy"
)

// POST /nested/v1/{table} end to end against the supatype Postgres image (see appmcp_bulk_live_test.go for
// how these are gated). The interface and its fields are those of appmcp_nested_live_test.go, with a
// unique field name per interface and a check that a field is not called "bad", so a child can break
// its own rule and a deleted child's name can move to a new one.

func newLiveNestedAPI(t *testing.T) *liveDB {
	return newLiveDB(t, "gwa", func(s string) []string {
		return []string{
			fmt.Sprintf(`create table %s.interface (
				id uuid primary key default gen_random_uuid(), owner uuid not null default auth.uid(), name text)`, s),
			fmt.Sprintf(`create table %s.interface_field (
				id uuid primary key default gen_random_uuid(),
				interface_id uuid not null references %s.interface (id) on delete cascade,
				name text check (name <> 'bad'), type text, unique (interface_id, name))`, s, s),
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
			Models:   nestedModels(nil),
		}
	})
}

// nestedAPI posts body as alice.
func (l *liveDB) nestedAPI(body string) (int, map[string]any) {
	l.t.Helper()
	return nestedAPIPost(l.t, l.rig, "interface", userToken(l.t, func(c jwt.MapClaims) { c["sub"] = aliceUser }), body)
}

func (l *liveDB) fieldNames(id string) string {
	l.t.Helper()
	return l.scalar(fmt.Sprintf(`select coalesce(string_agg(name, ',' order by name), '') from %s.interface_field where interface_id = '%s'`, l.schema, id))
}

// A create writes the parent and its children in one call, each child linked to the new parent, and the
// answer is the one the MCP route gives.
func TestLiveNestedAPICreateWritesTheParentAndItsChildren(t *testing.T) {
	l := newLiveNestedAPI(t)
	status, body := l.nestedAPI(`{"op":"create","record":{"name":"Shop"},"children":{"fields":{"create":[{"name":"sku","type":"text"},{"name":"qty","type":"int"}]}}}`)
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
	if names := l.fieldNames(id); names != "qty,sku" {
		t.Errorf("fields linked to the parent = %q, want qty,sku", names)
	}
}

// A child that breaks its own table's rule fails the whole call: the parent and the children before it
// are not written.
func TestLiveNestedAPIRollsBackWhenAChildBreaksItsRule(t *testing.T) {
	l := newLiveNestedAPI(t)
	status, body := l.nestedAPI(`{"op":"create","record":{"name":"Shop"},"children":{"fields":{"create":[{"name":"ok"},{"name":"bad"}]}}}`)
	if status == http.StatusOK {
		t.Fatalf("a child that breaks its check was written: %v", body)
	}
	if n := l.scalar(fmt.Sprintf(`select (select count(*) from %s.interface) + (select count(*) from %s.interface_field)`, l.schema, l.schema)); n != "0" {
		t.Errorf("rows written by a failed call = %s, want none", n)
	}
}

// A call that deletes a child and creates one of the same unique name succeeds, because deletes run
// before creates, and every change of the call is made.
func TestLiveNestedAPIUpdateCanMoveAUniqueNameFromADeletedChildToANewOne(t *testing.T) {
	l := newLiveNestedAPI(t)
	_, body := l.nestedAPI(`{"op":"create","record":{"name":"Shop"},"children":{"fields":{"create":[{"name":"a"},{"name":"b"}]}}}`)
	id := body["record"].(map[string]any)["id"].(string)
	created := fieldsOf(t, body)["created"]
	if len(created) != 2 {
		t.Fatalf("setup created = %v", created)
	}
	oldA := created[0].(map[string]any)["id"].(string)

	status, body := l.nestedAPI(fmt.Sprintf(`{"op":"update","key":{"id":%q},"children":{"fields":{
		"delete":[{"id":%q}],"create":[{"name":"a","type":"text"}]}}}`, id, oldA))
	if status != http.StatusOK {
		t.Fatalf("swap: %d %v", status, body)
	}
	if names := l.fieldNames(id); names != "a,b" {
		t.Errorf("fields = %q, want a,b", names)
	}
	if n := l.scalar(fmt.Sprintf(`select count(*) from %s.interface_field where id = '%s'`, l.schema, oldA)); n != "0" {
		t.Errorf("the deleted child is still there")
	}
}

// An update of a parent the caller cannot see is refused as not found, and none of its children are
// written.
func TestLiveNestedAPIUpdateOfAnUnseenParentIsNotFound(t *testing.T) {
	l := newLiveNestedAPI(t)
	status, body := l.nestedAPI(`{"op":"update","key":{"id":"6f1c0000-0000-0000-0000-000000000009"},"children":{"fields":{"create":[{"name":"c"}]}}}`)
	if status != http.StatusNotFound {
		t.Fatalf("answer %d %v, want 404", status, body)
	}
	if n := l.scalar(fmt.Sprintf(`select count(*) from %s.interface_field`, l.schema)); n != "0" {
		t.Errorf("fields = %s, want none written", n)
	}
}
