package proxy

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// silentTarget is a wss target that accepts the TCP connection and then never
// answers, so a TLS handshake with it waits for as long as the dial lets it.
func silentTarget(t *testing.T) *url.URL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	return &url.URL{Scheme: "wss", Host: ln.Addr().String()}
}

// withDialTimeout sets how long a dial may take for the length of the test.
func withDialTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	previous := dialTimeout
	t.Cleanup(func() { dialTimeout = previous })
	dialTimeout = d
}

// A client that goes away stops the dial its request started.
func TestWebSocketDialStopsWhenTheRequestIsCancelled(t *testing.T) {
	withDialTimeout(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	target := silentTarget(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		WebSocketProxy(target, http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), req)
	}()
	select {
	case <-done:
	case <-time.After(promptly):
		t.Fatalf("dial still running after %s", promptly)
	}
}

// The proxy answers 502 when the dial to a silent target gives up.
func TestWebSocketProxyAnswersBadGatewayWhenTheDialTimesOut(t *testing.T) {
	withDialTimeout(t, 100*time.Millisecond)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	rec := httptest.NewRecorder()
	WebSocketProxy(silentTarget(t), http.NotFoundHandler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", rec.Code)
	}
}
