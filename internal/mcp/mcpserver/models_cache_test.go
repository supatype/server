package mcpserver

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// steadyUpstream answers every request the same way and counts them.
type steadyUpstream struct {
	status int
	body   string
	calls  int
}

func (u *steadyUpstream) Do(context.Context, UpstreamRequest) (UpstreamResponse, error) {
	u.calls++
	return UpstreamResponse{Status: u.status, Body: []byte(u.body)}, nil
}

func cachedSource(up Upstream, now *time.Time) GatewaySchemaSource {
	return GatewaySchemaSource{Upstream: up, Cache: NewModelsCache(5*time.Second, func() time.Time { return *now })}
}

func TestModelsCacheReusesAnAnswerWithinTheTTL(t *testing.T) {
	now := time.Now()
	up := &steadyUpstream{status: http.StatusOK, body: pushedModels}
	src := cachedSource(up, &now)
	ctx, c := context.Background(), testCaller(testTenant)
	for i := 0; i < 3; i++ {
		if _, err := src.Models(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := src.Model(ctx, c, "Post"); err != nil {
		t.Fatal(err)
	}
	if n := up.calls; n != 1 {
		t.Fatalf("gateway asked %d times, want 1", n)
	}
	now = now.Add(6 * time.Second)
	if _, err := src.Models(ctx, c); err != nil {
		t.Fatal(err)
	}
	if n := up.calls; n != 2 {
		t.Fatalf("gateway asked %d times after the TTL, want 2", n)
	}
}

func TestModelsCacheNeverServesAnotherCallersToken(t *testing.T) {
	now := time.Now()
	up := &steadyUpstream{status: http.StatusOK, body: pushedModels}
	src := cachedSource(up, &now)
	a, b := testCaller(testTenant), testCaller(testTenant)
	b.Token = "another-token"
	for _, c := range []Caller{a, b} {
		if _, err := src.Models(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	if n := up.calls; n != 2 {
		t.Fatalf("gateway asked %d times, want 2: each token is asked for itself", n)
	}
}

func TestModelsCacheDoesNotKeepAFailure(t *testing.T) {
	now := time.Now()
	up := &steadyUpstream{status: http.StatusInternalServerError, body: `{}`}
	src := cachedSource(up, &now)
	for i := 0; i < 2; i++ {
		if _, err := src.Models(context.Background(), testCaller(testTenant)); err == nil {
			t.Fatal("want an error")
		}
	}
	if n := up.calls; n != 2 {
		t.Fatalf("gateway asked %d times, want 2: a failure is not cached", n)
	}
}

func TestModelsCacheStaysBounded(t *testing.T) {
	now := time.Now()
	cache := NewModelsCache(time.Hour, func() time.Time { return now })
	c := testCaller(testTenant)
	for i := 0; i < modelsCacheLimit*2; i++ {
		c.Token = string(rune('a'+i%26)) + time.Duration(i).String()
		cache.put(c, nil)
	}
	if n := cache.entries.size(); n > modelsCacheLimit {
		t.Fatalf("%d entries, want at most %d", n, modelsCacheLimit)
	}
}
