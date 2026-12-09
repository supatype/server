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

// A draft is matched to its stored record by one record_id, which cannot name a composite key.
func TestStudioDraftOfACompositeKeyIsRefused(t *testing.T) {
	up := &guardUpstream{}
	body := `{"model_table":"booking","record_id":"a","data":{"org":"x"}}`
	rec := guardSendConfig(t, up, compositeConfig(), "", http.MethodPost, "/rest/v1/rpc/create_draft", body, func(*http.Request) {})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "several columns") || len(up.writes()) != 0 {
		t.Errorf("got %d %s with %d writes", rec.Code, rec.Body, len(up.writes()))
	}
}
