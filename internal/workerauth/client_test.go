package workerauth_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/supatype/server/internal/workerauth"
)

// A redirect must not carry the header to wherever it points.
func TestClientFollowsNoRedirect(t *testing.T) {
	reached := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer elsewhere.Close()
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
	}))
	defer worker.Close()

	req, err := http.NewRequest(http.MethodGet, worker.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	workerauth.Sign(req, "s3cret")
	res, err := workerauth.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()

	if res.StatusCode != http.StatusTemporaryRedirect || reached {
		t.Fatalf("status %d, redirect target reached: %v", res.StatusCode, reached)
	}
}
