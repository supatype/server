package modelhooks

import (
	"strings"
	"testing"
)

func TestDraftsReadsACompositeRecordByEveryKeyColumn(t *testing.T) {
	loader, seen := draftsAgainst(t, 200, `[{"data":{"role":"admin"}}]`)

	data, err := loader.Load(callerRequest(), "memberships", RecordRef{Key: map[string]string{"seat": "3", "org": "acme"}}, nil)

	if err != nil || string(data) != `{"role":"admin"}` {
		t.Fatalf("got %s, %v", data, err)
	}
	got := seen()
	if got.URL.Path != "/memberships_versions" {
		t.Fatalf("path = %q", got.URL.Path)
	}
	q := got.URL.Query()
	if q.Get("record_org") != "eq.acme" || q.Get("record_seat") != "eq.3" {
		t.Fatalf("query = %v, want a filter on every key column", q)
	}
	if q.Has("record_id") {
		t.Fatalf("a composite read filtered on record_id: %v", q)
	}
	if q.Get("order") != "version.desc" || q.Get("limit") != "1" || q.Get("select") != "data" {
		t.Fatalf("query = %v", q)
	}
}

func TestDraftsRefusesACompositeReadWithNoKey(t *testing.T) {
	loader, seen := draftsAgainst(t, 200, `[{"data":{}}]`)

	_, err := loader.Load(callerRequest(), "memberships", RecordRef{Key: map[string]string{}}, nil)

	if err == nil || !strings.Contains(err.Error(), "no key") {
		t.Fatalf("err = %v, want a refusal that names the missing key", err)
	}
	if seen() != nil {
		t.Fatal("a read with no filter at all was sent: it would show the hook another record's draft")
	}
}
