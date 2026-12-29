package hookshttp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/supatype/server/internal/conf"
)

func TestHookAllowsExplicitLocalHTTPTarget(t *testing.T) {
	localHit := false
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localHit = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer local.Close()

	cfg := &conf.ExtensibilityPointConfiguration{URI: local.URL}
	if err := cfg.ValidateExtensibilityPoint(); err != nil {
		t.Fatalf("config refused local http hook: %v", err)
	}
	if err := New(WithRetries(1)).Dispatch(context.Background(), cfg, map[string]any{"event": "signup"}, &map[string]any{}); err != nil {
		t.Fatalf("dispatch to local http hook failed: %v", err)
	}
	if !localHit {
		t.Fatal("the local http hook target was not reached")
	}
}

func TestHookRejectsHTTPSLoopbackTarget(t *testing.T) {
	httpsHit := false
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpsHit = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer front.Close()

	cfg := &conf.ExtensibilityPointConfiguration{URI: front.URL}
	if err := cfg.ValidateExtensibilityPoint(); err == nil {
		t.Fatal("config accepted an https loopback hook")
	}
	if err := New(WithRetries(1)).Dispatch(context.Background(), cfg, map[string]any{"event": "signup"}, &map[string]any{}); err == nil {
		t.Fatal("dispatch succeeded against an https loopback target")
	}
	if httpsHit {
		t.Fatal("the https loopback hook target was reached")
	}
}

func TestHookRejectsNonLocalHTTPTargets(t *testing.T) {
	for _, rawURL := range []string{
		"http://example.com/hook",
		"http://10.0.0.1/hook",
		"http://169.254.169.254/latest/meta-data",
	} {
		t.Run(rawURL, func(t *testing.T) {
			cfg := &conf.ExtensibilityPointConfiguration{URI: rawURL}
			if err := cfg.ValidateExtensibilityPoint(); err == nil {
				t.Fatal("config accepted a non-local http hook")
			}
			if err := New(WithRetries(1)).Dispatch(context.Background(), cfg, map[string]any{"event": "signup"}, &map[string]any{}); err == nil {
				t.Fatal("dispatch succeeded against a non-local http target")
			}
		})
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
