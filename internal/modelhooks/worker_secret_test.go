package modelhooks

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/supatype/server/internal/workerauth"
)

// Every call is signed afresh, a repeated one included: the worker refuses a signature it has seen.
func TestEveryHookCallIsSignedAfresh(t *testing.T) {
	var got []string
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get(workerauth.Header))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(worker.Close)

	d := NewDispatcher(nil, "").WithWorkerSecret("the-secret")
	for range 2 {
		d.Call(context.Background(), worker.URL, EventBeforeChange, HookConfigView{}, []byte(`{}`), 1)
	}
	if len(got) != 2 || !strings.HasPrefix(got[0], "v1.") || !strings.HasPrefix(got[1], "v1.") || got[0] == got[1] {
		t.Errorf("the worker was given %q", got)
	}
	if strings.Contains(strings.Join(got, " "), "the-secret") {
		t.Errorf("the secret itself was sent: %q", got)
	}
}

// A hook that answers with a redirect must not have the signature carried to the address it names.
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
