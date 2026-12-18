package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
	"github.com/supatype/server/internal/restcache"
	"github.com/supatype/server/internal/rowcache"
)

func reconcileAPI(fn ReconcileRowCache) http.Handler {
	ks := keyspacetest.New()
	return Handler(Deps{
		Store: newMemStore(), Config: &config.Config{Mode: "standalone", ServiceRoleKey: serviceKey},
		Cache: ks, Platform: ks, Stats: restcache.NewCounter(), RowCacheReconcile: fn,
	})
}

func reconcileCall(t *testing.T, h http.Handler, method string) (int, map[string]any) {
	t.Helper()
	rec := call(t, h, method, "/cache/rowcache/reconcile", serviceKey, "")
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %q", rec.Body.String())
	}
	return rec.Code, body
}

func TestTheReconcileEndpointAnswersWhatItDid(t *testing.T) {
	h := reconcileAPI(func(context.Context) (rowcache.Outcome, error) {
		return rowcache.Outcome{
			Registered:   []string{"company"},
			Unregistered: []string{"old"},
			Skipped:      []rowcache.Skip{{Table: "audit_log", Reason: "no primary key"}},
		}, nil
	})
	code, body := reconcileCall(t, h, http.MethodPost)
	if code != http.StatusOK {
		t.Fatalf("status = %d: %v", code, body)
	}
	if got := body["registered"].([]any); len(got) != 1 || got[0] != "company" {
		t.Errorf("registered = %v", got)
	}
	if got := body["unregistered"].([]any); len(got) != 1 || got[0] != "old" {
		t.Errorf("unregistered = %v", got)
	}
	skipped := body["skipped"].([]any)[0].(map[string]any)
	if skipped["table"] != "audit_log" || skipped["reason"] != "no primary key" {
		t.Errorf("skipped = %v", skipped)
	}
	if _, has := body["unavailable"]; has {
		t.Errorf("unavailable is set on a pass that ran: %v", body)
	}
}

func TestAConvergedReconcileAnswersAnEmptyObject(t *testing.T) {
	h := reconcileAPI(func(context.Context) (rowcache.Outcome, error) { return rowcache.Outcome{}, nil })
	if code, body := reconcileCall(t, h, http.MethodPost); code != http.StatusOK || len(body) != 0 {
		t.Errorf("got %d %v, want 200 {}", code, body)
	}
}

func TestTheReconcileEndpointSaysWhenThereIsNoRowCache(t *testing.T) {
	h := reconcileAPI(func(context.Context) (rowcache.Outcome, error) { return rowcache.Outcome{}, rowcache.ErrUnavailable })
	code, body := reconcileCall(t, h, http.MethodPost)
	if code != http.StatusOK || body["unavailable"] != true {
		t.Errorf("got %d %v, want 200 with unavailable: true", code, body)
	}
}

func TestTheReconcileEndpointReportsAFailure(t *testing.T) {
	h := reconcileAPI(func(context.Context) (rowcache.Outcome, error) { return rowcache.Outcome{}, errors.New("boom") })
	code, body := reconcileCall(t, h, http.MethodPost)
	if code != http.StatusInternalServerError || body["error"] != "boom" {
		t.Errorf("got %d %v, want 500 with the error", code, body)
	}
}

func TestTheReconcileEndpointIsUnavailableWithNoDatabase(t *testing.T) {
	code, body := reconcileCall(t, reconcileAPI(nil), http.MethodPost)
	if code != http.StatusServiceUnavailable || body["error"] == nil {
		t.Errorf("got %d %v, want 503", code, body)
	}
}

func TestTheReconcileEndpointTakesPostOnlyAndTheServiceRole(t *testing.T) {
	ran := 0
	h := reconcileAPI(func(context.Context) (rowcache.Outcome, error) { ran++; return rowcache.Outcome{}, nil })
	if code, _ := reconcileCall(t, h, http.MethodGet); code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want 405", code)
	}
	if rec := call(t, h, http.MethodPost, "/cache/rowcache/reconcile", "", ""); rec.Code != http.StatusForbidden {
		t.Errorf("no token = %d, want 403", rec.Code)
	}
	if ran != 0 {
		t.Errorf("a refused call still reconciled %d times", ran)
	}
}
