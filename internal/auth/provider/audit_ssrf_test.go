package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestCustomOAuthMakeRequestRefusesLoopbackTarget(t *testing.T) {
	internalHit := false
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHit = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"email":"a@example.com"}`))
	}))
	defer internal.Close()

	cfg := &oauth2.Config{}
	tok := &oauth2.Token{AccessToken: "test", TokenType: "Bearer"}
	var claims Claims
	if err := makeRequest(context.Background(), tok, cfg, internal.URL, &claims); err == nil {
		t.Fatal("makeRequest succeeded against a loopback target")
	}
	if internalHit {
		t.Fatal("the loopback userinfo target was reached")
	}
}

func TestCustomOAuthMakeRequestRefusesRedirectToInternal(t *testing.T) {
	internalHit := false
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHit = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"email":"a@example.com"}`))
	}))
	defer internal.Close()

	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/userinfo", http.StatusFound)
	}))
	defer front.Close()

	oldTransport := http.DefaultTransport
	http.DefaultTransport = front.Client().Transport
	defer func() { http.DefaultTransport = oldTransport }()

	cfg := &oauth2.Config{}
	tok := &oauth2.Token{AccessToken: "test", TokenType: "Bearer"}
	var claims Claims
	if err := makeRequest(context.Background(), tok, cfg, front.URL, &claims); err == nil {
		t.Fatal("makeRequest followed a redirect without error")
	}
	if internalHit {
		t.Fatal("redirect was followed to the internal server")
	}
}

func TestOIDCProviderCacheRefusesLoopbackDiscovery(t *testing.T) {
	var fetchCount atomic.Int64
	server := newTestOIDCServer(&fetchCount)
	defer server.Close()

	cache := NewOIDCProviderCache(time.Hour)
	if _, err := cache.GetProvider(context.Background(), server.URL); err == nil {
		t.Fatal("OIDC discovery succeeded against a loopback issuer")
	}
	if fetchCount.Load() != 0 {
		t.Fatalf("loopback discovery server received %d requests", fetchCount.Load())
	}
}

func TestCustomOAuthMakeRequestRefusesRedirectHop(t *testing.T) {
	internalHit := false
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHit = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"email":"a@example.com"}`))
	}))
	defer internal.Close()

	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/userinfo", http.StatusFound)
	}))
	defer front.Close()

	previous := newProviderTransport
	newProviderTransport = func(time.Duration) http.RoundTripper {
		return front.Client().Transport
	}
	t.Cleanup(func() { newProviderTransport = previous })

	cfg := &oauth2.Config{}
	tok := &oauth2.Token{AccessToken: "test", TokenType: "Bearer"}
	var claims Claims
	if err := makeRequest(context.Background(), tok, cfg, front.URL, &claims); err == nil {
		t.Fatal("makeRequest followed a redirect without error")
	}
	if internalHit {
		t.Fatal("redirect hop was followed to the internal server")
	}
}
