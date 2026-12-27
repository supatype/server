package modelhooks

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/supatype/server/internal/workerauth"
)

func TestHookCallCarriesTheWorkerSecret(t *testing.T) {
	var got atomic.Value
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Get(workerauth.Header))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(worker.Close)

	d := NewDispatcher(nil, "").WithWorkerSecret("the-secret")
	d.Call(context.Background(), worker.URL, EventBeforeChange, HookConfigView{}, []byte(`{}`), 1)
	if got.Load() != "the-secret" {
		t.Errorf("the worker was given %q", got.Load())
	}
}

// A hook that answers with a redirect must not have the secret carried to the address it names.
func TestHookRedirectIsNotFollowedWithTheWorkerSecret(t *testing.T) {
	var leaked atomic.Bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		leaked.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(elsewhere.Close)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(worker.Close)

	d := NewDispatcher(nil, "").WithWorkerSecret("the-secret")
	out := d.Call(context.Background(), worker.URL, EventBeforeChange, HookConfigView{}, []byte(`{}`), 1)
	if leaked.Load() {
		t.Error("the redirect was followed")
	}
	if out.Kind != OutcomeUnavailable {
		t.Errorf("outcome = %v, want unavailable", out.Kind)
	}
}
