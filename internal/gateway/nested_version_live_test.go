package gateway

import (
	"fmt"
	"net/http"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/proxy"
)

// Version settings, has-one children and the engine's write rules on POST /nested/v1/{table}, against a
// real Postgres (gated as appmcp_bulk_live_test.go is). The engine's own triggers are not in this image,
// so each test installs a small stand-in that reads the same settings and raises the same errors as
// Write-Rules-And-Aggregate-Versions-Plan section 8 says, which is what the route has to carry and map.

// newLiveVersioned is the interface and its fields, a has-one detail keyed by the interface, a deferred
// trigger that records the settings and refuses a stale expected version, and a trigger that fixes the
// owner after create.
func newLiveVersioned(t *testing.T) *liveDB {
	return newLiveDB(t, "gwv", func(s string) []string {
		return []string{
			fmt.Sprintf(`create table %s.interface (
				id uuid primary key default gen_random_uuid(), owner uuid not null default auth.uid(), name text)`, s),
			fmt.Sprintf(`create table %s.interface_field (
				id uuid primary key default gen_random_uuid(),
				interface_id uuid not null references %s.interface (id) on delete cascade, name text)`, s, s),
			fmt.Sprintf(`create table %s.interface_detail (
				id uuid primary key references %s.interface (id) on delete cascade, notes text)`, s, s),
			fmt.Sprintf(`create table %s.version_log (bump text, summary text, expected text)`, s),
			fmt.Sprintf(`create function %s.record_version() returns trigger language plpgsql as $f$
				declare want text := nullif(current_setting('supatype.expected_version', true), '');
				begin
					if want is not null and want <> '1.0.0' then
						raise exception using errcode = 'PT409', message = 'version_conflict',
							detail = json_build_object('code', 'version_conflict', 'table', 'interface', 'key', new.id::text,
								'expected', want, 'current', '1.0.0')::text;
					end if;
					insert into %s.version_log values (current_setting('supatype.version_bump', true),
						current_setting('supatype.change_summary', true), want);
					return null;
				end $f$`, s, s),
			fmt.Sprintf(`create constraint trigger record_version after insert or update on %s.interface
				deferrable initially deferred for each row execute function %s.record_version()`, s, s),
			fmt.Sprintf(`create function %s.fix_owner() returns trigger language plpgsql as $f$
				begin
					if new.owner is distinct from old.owner then
						raise exception using errcode = '42501', message = 'column "owner" cannot be changed after the row is created',
							detail = '{"code":"immutable_column","table":"interface","column":"owner"}';
					end if;
					return new;
				end $f$`, s),
			fmt.Sprintf(`create trigger fix_owner before update on %s.interface for each row execute function %s.fix_owner()`, s, s),
			fmt.Sprintf(`alter table %s.interface enable row level security`, s),
			fmt.Sprintf(`alter table %s.interface_field enable row level security`, s),
			fmt.Sprintf(`alter table %s.interface_detail enable row level security`, s),
			fmt.Sprintf(`create policy own on %s.interface using (owner = auth.uid()) with check (owner = auth.uid())`, s),
			fmt.Sprintf(`create policy own on %s.interface_field using (exists (
				select 1 from %s.interface i where i.id = interface_id and i.owner = auth.uid()))`, s, s),
			fmt.Sprintf(`create policy own on %s.interface_detail using (exists (
				select 1 from %s.interface i where i.id = id and i.owner = auth.uid()))`, s, s),
			fmt.Sprintf(`grant select, insert, update, delete on %s.interface, %s.interface_field, %s.interface_detail to authenticated`, s, s, s),
			fmt.Sprintf(`grant insert on %s.version_log to authenticated`, s),
		}
	}, func(s string) *proxy.RouteManifest {
		return &proxy.RouteManifest{
			Schema:   s,
			Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceFunctions: true, proxy.ServiceRealtime: true}),
			Models:   detailModels(versioned),
		}
	})
}

func (l *liveDB) nestedAs(user, body string) (int, map[string]any) {
	l.t.Helper()
	return nestedAPIPost(l.t, l.rig, "interface", userToken(l.t, func(c jwt.MapClaims) { c["sub"] = user }), body)
}

func TestLiveNestedSettingsReachTheDeferredTrigger(t *testing.T) {
	l := newLiveVersioned(t)
	status, body := l.nestedAs(aliceUser, `{"op":"create","record":{"name":"Shop"},"version_bump":"minor","change_summary":"first cut",
		"children":{"fields":{"create":[{"name":"sku"}]}}}`)
	if status != http.StatusOK {
		t.Fatalf("create: %d %v", status, body)
	}
	got := l.scalar(fmt.Sprintf(`select string_agg(bump || '/' || summary, ',') from %s.version_log`, l.schema))
	if got != "minor/first cut" {
		t.Errorf("settings seen by the trigger = %q, want minor/first cut", got)
	}
}

func TestLiveNestedStaleSaveIs409WithTheContractBodyAndWritesNothing(t *testing.T) {
	l := newLiveVersioned(t)
	_, body := l.nestedAs(aliceUser, `{"op":"create","record":{"name":"Shop"},"children":{"fields":{"create":[{"name":"sku"}]}}}`)
	id := body["record"].(map[string]any)["id"].(string)
	status, body := l.nestedAs(aliceUser, fmt.Sprintf(`{"op":"update","key":{"id":%q},"record":{"name":"Renamed"},
		"expected_version":"0.9.0","children":{"fields":{"create":[{"name":"qty"}]}}}`, id))
	if status != http.StatusConflict || body["code"] != "version_conflict" || body["expected_version"] != "0.9.0" || body["current_version"] != "1.0.0" {
		t.Fatalf("answer %d %v, want 409 version_conflict naming both versions", status, body)
	}
	if got := l.scalar(fmt.Sprintf(`select name from %s.interface where id = '%s'`, l.schema, id)); got != "Shop" {
		t.Errorf("name = %q after a refused save, want Shop", got)
	}
	if names := l.fieldNames(id); names != "sku" {
		t.Errorf("fields = %q after a refused save, want sku", names)
	}
	if status, body = l.nestedAs(aliceUser, fmt.Sprintf(`{"op":"update","key":{"id":%q},"record":{"name":"Renamed"},"expected_version":"1.0.0",
		"children":{"fields":{"create":[{"name":"qty"}]}}}`, id)); status != http.StatusOK {
		t.Errorf("a save at the current version: %d %v, want 200", status, body)
	}
}

func TestLiveNestedAFixedColumnIs403WithTheColumnNamed(t *testing.T) {
	l := newLiveVersioned(t)
	_, body := l.nestedAs(aliceUser, `{"op":"create","record":{"name":"Shop"},"children":{"fields":{"create":[{"name":"sku"}]}}}`)
	id := body["record"].(map[string]any)["id"].(string)
	status, body := l.nestedAs(aliceUser, fmt.Sprintf(`{"op":"update","key":{"id":%q},"record":{"owner":"6f1c0000-0000-0000-0000-000000000009"},
		"children":{"fields":{"create":[{"name":"qty"}]}}}`, id))
	if status != http.StatusForbidden || body["code"] != "immutable_column" || body["column"] != "owner" {
		t.Fatalf("answer %d %v, want 403 immutable_column on owner", status, body)
	}
}

func TestLiveNestedHasOneIsCreatedThenUpdatedByTheParentsKey(t *testing.T) {
	l := newLiveVersioned(t)
	status, body := l.nestedAs(aliceUser, `{"op":"create","record":{"name":"Shop"},"children":{"detail":{"create":[{"notes":"v1"}]}}}`)
	if status != http.StatusOK {
		t.Fatalf("create: %d %v", status, body)
	}
	id := body["record"].(map[string]any)["id"].(string)
	if got := l.scalar(fmt.Sprintf(`select notes from %s.interface_detail where id = '%s'`, l.schema, id)); got != "v1" {
		t.Fatalf("detail notes = %q, want v1", got)
	}
	status, body = l.nestedAs(aliceUser, fmt.Sprintf(`{"op":"update","key":{"id":%q},"children":{"detail":{"update":[{"notes":"v2"}]}}}`, id))
	if status != http.StatusOK {
		t.Fatalf("update: %d %v", status, body)
	}
	if got := l.scalar(fmt.Sprintf(`select notes from %s.interface_detail where id = '%s'`, l.schema, id)); got != "v2" {
		t.Errorf("detail notes = %q, want v2", got)
	}
	status, body = l.nestedAs(aliceUser, fmt.Sprintf(`{"op":"update","key":{"id":%q},"children":{"detail":{"create":[{"notes":"again"}]}}}`, id))
	if status != http.StatusConflict {
		t.Errorf("a second detail: %d %v, want 409 conflict", status, body)
	}
}
