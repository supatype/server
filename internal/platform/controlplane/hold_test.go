package controlplane

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"
)

// The gateway asks whether its organisation takes new users this month, and
// about one person, on a signed path that names the project and the person.
func TestSignInHoldSignsTheEscapedPathAndReadsTheAnswer(t *testing.T) {
	var gotRaw, gotSig string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotRaw = r.URL.EscapedPath()
		gotSig = r.Header.Get("X-Supatype-Internal-Sig")
		_, _ = w.Write([]byte(`{"held":true,"counted":true}`))
	})

	hold, err := c.SignInHold(context.Background(), "proj-1", "oidc:auth0:a/b")
	if err != nil {
		t.Fatal(err)
	}
	if !hold.Held || !hold.Counted {
		t.Errorf("hold = %+v", hold)
	}
	want := "/internal/projects/proj-1/mau-hold/oidc:auth0:a%2Fb"
	if gotRaw != want {
		t.Errorf("path = %q, want %q", gotRaw, want)
	}
	if _, sig := Sign("secret", "GET", want, fixedNow()); gotSig != sig {
		t.Error("the escaped path, as sent, must be what is signed")
	}
}

func TestSignInHoldWithoutAPersonAsksOnlyAboutTheOrg(t *testing.T) {
	var gotPath string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"held":false}`))
	})
	hold, err := c.SignInHold(context.Background(), "proj-1", "")
	if err != nil || hold.Held {
		t.Fatalf("hold = %+v, err = %v", hold, err)
	}
	if gotPath != "/internal/projects/proj-1/mau-hold" {
		t.Errorf("path = %q", gotPath)
	}
}

func TestSignInHoldReportsAnUnexpectedStatus(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	if _, err := c.SignInHold(context.Background(), "proj-1", ""); !errors.Is(err, ErrRefused) {
		t.Errorf("a refused call must be an ErrRefused, so the caller can fail open and say so: %v", err)
	}
}

type countingHolds struct {
	mu    sync.Mutex
	calls int
	held  bool
	err   error
}

func (h *countingHolds) SignInHold(context.Context, string, string) (SignInHold, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	return SignInHold{Held: h.held}, h.err
}

// The held state is asked once and then trusted briefly, so a held org's
// sign-ins do not each wait on the control plane for it, and a lift reaches
// the gateway within the lifetime.
func TestHoldCacheRemembersTheAnswerForItsLifetime(t *testing.T) {
	now := fixedNow()
	lookup := &countingHolds{held: true}
	cache := &HoldCache{Lookup: lookup, TTL: 30 * time.Second, Now: func() time.Time { return now }}

	first := cache.Held(context.Background(), "proj-1")
	second := cache.Held(context.Background(), "proj-1")
	if !first || !second {
		t.Fatal("want held both times")
	}
	if lookup.calls != 1 {
		t.Errorf("lookups = %d, want 1 inside the lifetime", lookup.calls)
	}
	lookup.held = false
	now = now.Add(31 * time.Second)
	if cache.Held(context.Background(), "proj-1") {
		t.Error("a lifted hold must reach the gateway once the lifetime is over")
	}
}

// A control plane that cannot answer must never stop anyone signing in.
func TestHoldCacheFailsOpen(t *testing.T) {
	lookup := &countingHolds{held: true, err: errors.New("unreachable")}
	cache := &HoldCache{Lookup: lookup, Now: fixedNow}
	if cache.Held(context.Background(), "proj-1") {
		t.Error("a failed lookup must read as not held")
	}
	cache.Held(context.Background(), "proj-1")
	if lookup.calls != 1 {
		t.Errorf("a failure is remembered too, lookups = %d", lookup.calls)
	}
}

// OnFailure hears each failed lookup once, not each cached repeat of it, so a
// gateway whose hold check is refused says so instead of quietly never holding.
func TestHoldCacheReportsFailuresOnce(t *testing.T) {
	lookup := &countingHolds{err: ErrRefused}
	var told []error
	cache := &HoldCache{Lookup: lookup, Now: fixedNow, OnFailure: func(_ string, err error) { told = append(told, err) }}
	for i := 0; i < 5; i++ {
		cache.Held(context.Background(), "proj-1")
	}
	if len(told) != 1 || !errors.Is(told[0], ErrRefused) {
		t.Errorf("told %v, want the one refusal", told)
	}
}

func TestSignInHoldReportsARequestItCannotBuild(t *testing.T) {
	c := &Client{BaseURL: "://nonsense", HTTP: &http.Client{}}
	if _, err := c.SignInHold(context.Background(), "proj-1", ""); err == nil {
		t.Error("an unusable base URL must be an error")
	}
}

func TestSignInHoldReportsAnUnreachableControlPlane(t *testing.T) {
	c := &Client{BaseURL: "http://127.0.0.1:1", HTTP: &http.Client{Timeout: time.Second}}
	if _, err := c.SignInHold(context.Background(), "proj-1", ""); err == nil {
		t.Error("a connection that fails must be an error")
	}
}

func TestSignInHoldReportsAnAnswerItCannotRead(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"held":`)) })
	if _, err := c.SignInHold(context.Background(), "proj-1", ""); err == nil {
		t.Error("a truncated answer must be an error, not a guess")
	}
}

// Without an injected clock the cache keeps real time, and a fresh answer is
// still inside its lifetime on the next call.
func TestHoldCacheKeepsRealTimeByDefault(t *testing.T) {
	lookup := &countingHolds{held: true}
	cache := &HoldCache{Lookup: lookup}
	first := cache.Held(context.Background(), "proj-1")
	second := cache.Held(context.Background(), "proj-1")
	if !first || !second {
		t.Fatal("want held both times")
	}
	if lookup.calls != 1 {
		t.Errorf("lookups = %d, want 1 inside the default lifetime", lookup.calls)
	}
}
