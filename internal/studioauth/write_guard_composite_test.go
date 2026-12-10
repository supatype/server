package studioauth

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/supatype/server/internal/studiobootstrap"
)

// compositeTables are tables keyed on two columns: one whose database fills both, one where the
// caller types them.
var compositeTables = map[string]studiobootstrap.TableProtection{
	"seat":    {Keys: []string{"org", "no"}, KeyGenerated: true},
	"booking": {Keys: []string{"org", "no"}},
}

func compositeConfig() Config {
	cfg := membershipConfig("editor")
	cfg.WriteProtection = func(context.Context) (map[string]studiobootstrap.TableProtection, bool) {
		return compositeTables, true
	}
	return cfg
}

func TestProtectedColumnsHoldEveryKeyColumn(t *testing.T) {
	got := protectedColumns(studiobootstrap.TableProtection{Keys: []string{"org", "no"}, Managed: []string{"b"}})
	if !slices.Equal(got, []string{"b", "no", "org"}) {
		t.Errorf("got %v", got)
	}
}

func TestATableKeyedOnSeveralColumnsIsProtected(t *testing.T) {
	if tableUnprotected(studiobootstrap.TableProtection{Keys: []string{"org", "no"}}) {
		t.Error("a table with a composite key and nothing else was treated as unprotected")
	}
}

func TestStudioUpdateRefusesAChangeToAnyKeyColumn(t *testing.T) {
	for _, field := range []string{"org", "no"} {
		up := &guardUpstream{rows: `[{"` + field + `":"stored"}]`}
		rec := guardSendConfig(t, up, compositeConfig(), "", http.MethodPatch, "/rest/v1/booking?org=eq.a&no=eq.1", `{"`+field+`":"forged"}`, func(*http.Request) {})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), field) || len(up.writes()) != 0 {
			t.Errorf("%s: got %d %s with %d writes, want a 400 naming it", field, rec.Code, rec.Body, len(up.writes()))
		}
	}
}

func TestStudioCreateDropsEveryKeyColumnTheDatabaseFills(t *testing.T) {
	up := &guardUpstream{}
	rec := guardSendConfig(t, up, compositeConfig(), "", http.MethodPost, "/rest/v1/seat", `{"org":"a","no":1,"title":"x"}`, func(*http.Request) {})
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body)
	}
	if row := forwardedRow(t, up); row["org"] != nil || row["no"] != nil || row["title"] != "x" {
		t.Errorf("a generated key column was forwarded: %v", row)
	}
}

func TestStudioCreateKeepsKeyColumnsTheCallerTypes(t *testing.T) {
	up := &guardUpstream{}
	guardSendConfig(t, up, compositeConfig(), "", http.MethodPost, "/rest/v1/booking", `{"org":"a","no":1}`, func(*http.Request) {})
	if row := forwardedRow(t, up); row["org"] != "a" || row["no"] != float64(1) {
		t.Errorf("typed key columns were dropped: %v", row)
	}
}

const upgradeEngine = "Studio cannot check this draft on this engine; upgrade the engine"

// A fallback check compares a draft with one stored record found by a single record_id. It cannot
// name a composite record, and an engine that can save one drafts there writes the database marker
// that makes this check stand down, so refusing is right and never reached in practice.
func TestStudioDraftOfACompositeKeyIsRefused(t *testing.T) {
	bodies := map[string]string{
		"a record_id":       `{"model_table":"booking","record_id":"a","data":{"org":"x"}}`,
		"a record_key":      `{"model_table":"booking","record_key":{"org":"a","no":1},"data":{"org":"x"}}`,
		"object record_ids": `{"model_table":"booking","record_ids":[{"org":"a","no":1}],"data":{"org":"x"}}`,
	}
	for name, body := range bodies {
		for _, fn := range []string{"create_draft", "save_drafts"} {
			up := &guardUpstream{}
			rec := guardSendConfig(t, up, compositeConfig(), "", http.MethodPost, "/rest/v1/rpc/"+fn, body, func(*http.Request) {})
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), upgradeEngine) || len(up.writes()) != 0 {
				t.Errorf("%s %s: got %d %s with %d writes", fn, name, rec.Code, rec.Body, len(up.writes()))
			}
		}
	}
}

// A record_key or an object in record_ids can only mean a composite record, so a table keyed on one
// column that is sent one is not checkable either.
func TestStudioDraftNamedByAKeyObjectIsRefusedOnAnyProtectedTable(t *testing.T) {
	bodies := []string{
		`{"model_table":"todo","record_key":{"id":"7"},"data":{"created_by":"u2"}}`,
		`{"model_table":"todo","record_ids":[{"id":"7"}],"data":{"created_by":"u2"}}`,
		`{"model_table":"todo","record_ids":["7",{"id":"8"}],"data":{"created_by":"u2"}}`,
	}
	for _, body := range bodies {
		up := &guardUpstream{rows: `[{"created_by":"u1"}]`}
		rec := guardSend(t, up, "editor", "", http.MethodPost, "/rest/v1/rpc/create_draft", body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), upgradeEngine) || len(up.writes()) != 0 {
			t.Errorf("%s: got %d %s with %d writes", body, rec.Code, rec.Body, len(up.writes()))
		}
	}
}

// A model with nothing protected has nothing to compare, whatever names its record.
func TestStudioDraftOfAnUnprotectedModelIsNotRefusedForItsKey(t *testing.T) {
	up := &guardUpstream{}
	body := `{"model_table":"notes","record_key":{"org":"a","no":1},"data":{"title":"x"}}`
	rec := guardSendConfig(t, up, compositeConfig(), "", http.MethodPost, "/rest/v1/rpc/create_draft", body, func(*http.Request) {})
	if rec.Code != http.StatusOK || len(up.writes()) != 1 {
		t.Errorf("got %d %s with %d writes, want it passed on", rec.Code, rec.Body, len(up.writes()))
	}
}
