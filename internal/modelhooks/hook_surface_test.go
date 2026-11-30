package modelhooks

import (
	"net/http"
	"sync"
	"testing"
)

// A hook has to be able to tell that a write came through the app MCP: the gateway marks the request
// it forwards with X-Supatype-Via and X-Supatype-Mcp-Client, and the call the hook gets must carry them.
func TestHookIsToldWhenTheWriteCameThroughTheAppMCP(t *testing.T) {
	var mu sync.Mutex
	var via, client string
	var called bool
	s := newStack(t, beforeHooks("check"), func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		called = true
		via, client = r.Header.Get("X-Supatype-Via"), r.Header.Get("X-Supatype-Mcp-Client")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}, nil)

	res := do(t, s, http.MethodPost, "/posts", `{"title":"x"}`, "X-Supatype-Via", "mcp", "X-Supatype-Mcp-Client", "client-9")
	_ = res.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if !called {
		t.Fatal("the hook was never called")
	}
	if via != "mcp" || client != "client-9" {
		t.Fatalf("hook saw via=%q client=%q, want mcp and client-9", via, client)
	}
}

// A write that did not come through the MCP says nothing, and any other value of the marker is not passed on.
func TestHookIsNotToldAnythingElseAboutTheSurface(t *testing.T) {
	var mu sync.Mutex
	var via, client string
	var called bool
	s := newStack(t, beforeHooks("check"), func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		called = true
		via, client = r.Header.Get("X-Supatype-Via"), r.Header.Get("X-Supatype-Mcp-Client")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}, nil)

	res := do(t, s, http.MethodPost, "/posts", `{"title":"x"}`, "X-Supatype-Via", "forged", "X-Supatype-Mcp-Client", "client-9")
	_ = res.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if !called {
		t.Fatal("the hook was never called")
	}
	if via != "" || client != "" {
		t.Fatalf("hook saw via=%q client=%q, want neither", via, client)
	}
}
