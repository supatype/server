package hookshttp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/supatype/server/internal/conf"
)

func TestHookRefusesLoopbackTarget(t *testing.T) {
	internalHit := false
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHit = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer internal.Close()

	cfg := &conf.ExtensibilityPointConfiguration{URI: internal.URL}
	if err := New().Dispatch(context.Background(), cfg, map[string]any{"event": "signup"}, &map[string]any{}); err == nil {
		t.Fatal("dispatch succeeded against a loopback target")
	}
	if internalHit {
		t.Fatal("the loopback hook target was reached")
	}
}

func TestHookRefusesRedirectToInternal(t *testing.T) {
	internalHit := false
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHit = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer internal.Close()

	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/hook-target", http.StatusTemporaryRedirect)
	}))
	defer front.Close()

	oldTransport := http.DefaultTransport
	http.DefaultTransport = front.Client().Transport
	defer func() { http.DefaultTransport = oldTransport }()

	cfg := &conf.ExtensibilityPointConfiguration{URI: front.URL}
	if err := New().Dispatch(context.Background(), cfg, map[string]any{"event": "signup"}, &map[string]any{}); err == nil {
		t.Fatal("dispatch followed a redirect without error")
	}
	if internalHit {
		t.Fatal("redirect was followed to the internal server")
	}
}

func TestHookRefusesRedirectHopWhenFrontReachable(t *testing.T) {
	internalHit := false
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHit = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer internal.Close()

	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/hook-target", http.StatusTemporaryRedirect)
	}))
	defer front.Close()

	dr := New(WithRetries(1))
	dr.transport = front.Client().Transport
	cfg := &conf.ExtensibilityPointConfiguration{URI: front.URL}
	if err := dr.Dispatch(context.Background(), cfg, map[string]any{"event": "signup"}, &map[string]any{}); err == nil {
		t.Fatal("dispatch followed a redirect without error")
	}
	if internalHit {
		t.Fatal("redirect hop was followed to the internal server")
	}
}
