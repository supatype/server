package netguard

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/supatype/server/internal/cimd"
)

func get(t *testing.T, c *http.Client, url string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c.Do(req)
}

func TestTheGuardRefusesALoopbackTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	resp, err := get(t, Client(time.Second, false), srv.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("a loopback target was reached with the guard on")
	}
	if !errors.Is(err, cimd.ErrBlockedAddress) {
		t.Errorf("error = %v, want the blocked address error", err)
	}
}

func TestTheSettingLetsALoopbackTargetThrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	defer srv.Close()
	resp, err := get(t, Client(time.Second, true), srv.URL)
	if err != nil {
		t.Fatalf("a loopback target was refused with the guard off: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusTeapot {
		t.Errorf("status = %d", resp.StatusCode)
	}
}

func TestARedirectIsAnAnswerNotSomethingToFollow(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()
	resp, err := get(t, Client(time.Second, true), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusFound {
		t.Errorf("status = %d, want the redirect itself", resp.StatusCode)
	}
}

func TestTransportIsTheStandardOneOnlyWhenTheGuardIsOff(t *testing.T) {
	if Transport(time.Second, true) != nil {
		t.Error("the guard is off, so the standard transport is expected")
	}
	if Transport(time.Second, false) == nil {
		t.Error("the guard is on, so a guarded transport is expected")
	}
}
