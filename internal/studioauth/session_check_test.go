package studioauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
)

func sessionTestConfig(check SessionCheck) Config {
	return Config{
		JWTSecret:    testSecret,
		AdminRoles:   DefaultAdminRoles,
		SessionCheck: check,
		StudioRole:   func(string) (string, bool) { return "admin", true },
	}
}

func sessionTestRequest(claims jwt.MapClaims) *http.Request {
	if _, ok := claims["exp"]; !ok {
		claims["exp"] = time.Now().Add(time.Hour).Unix()
	}
	req := httptest.NewRequest(http.MethodGet, "/studio/auth/verify", nil)
	req.Header.Set("Authorization", "Bearer "+signClaims(claims))
	return req
}

func TestResolveAccessRefusesATokenWhoseSessionWasDeleted(t *testing.T) {
	cfg := sessionTestConfig(func(context.Context, string) error { return ErrSessionEnded })
	res := ResolveAccess(sessionTestRequest(jwt.MapClaims{"sub": "u1", "session_id": "s1"}), cfg)
	if res.Allowed {
		t.Fatal("a token whose session is gone must be refused")
	}
	if got := refusalStatus(res); got != http.StatusUnauthorized {
		t.Fatalf("a dead session must answer 401 so the client signs in again, got %d", got)
	}
}

func TestResolveAccessAdmitsALiveSessionAndPassesItsID(t *testing.T) {
	var seen string
	cfg := sessionTestConfig(func(_ context.Context, id string) error { seen = id; return nil })
	res := ResolveAccess(sessionTestRequest(jwt.MapClaims{"sub": "u1", "session_id": "s1"}), cfg)
	if !res.Allowed || res.Role != "admin" {
		t.Fatalf("a live session must be admitted, got allowed=%v msg=%q", res.Allowed, res.Message)
	}
	if seen != "s1" {
		t.Fatalf("the check must receive the token's session_id, got %q", seen)
	}
}

func TestResolveAccessRefusesATokenWithNoSessionID(t *testing.T) {
	called := false
	cfg := sessionTestConfig(func(context.Context, string) error { called = true; return nil })
	res := ResolveAccess(sessionTestRequest(jwt.MapClaims{"sub": "u1"}), cfg)
	if res.Allowed || refusalStatus(res) != http.StatusUnauthorized {
		t.Fatalf("no session_id must be a 401, got allowed=%v status=%d", res.Allowed, refusalStatus(res))
	}
	if called {
		t.Fatal("there is nothing to look up without a session_id")
	}
}

func TestResolveAccessFailsClosedWhenTheSessionLookupFails(t *testing.T) {
	cfg := sessionTestConfig(func(context.Context, string) error { return errors.New("db down") })
	res := ResolveAccess(sessionTestRequest(jwt.MapClaims{"sub": "u1", "session_id": "s1"}), cfg)
	if res.Allowed {
		t.Fatal("an unreadable session must not admit")
	}
	if got := refusalStatus(res); got != http.StatusServiceUnavailable {
		t.Fatalf("an undecided check is a 503, got %d", got)
	}
}

func TestResolveAccessWithNoSessionCheckKeepsTheOldBehaviour(t *testing.T) {
	cfg := sessionTestConfig(nil)
	if res := ResolveAccess(sessionTestRequest(jwt.MapClaims{"sub": "u1"}), cfg); !res.Allowed {
		t.Fatalf("no check configured must not refuse, got %q", res.Message)
	}
}

func TestResolveAccessEndedSessionBeatsMissingMembership(t *testing.T) {
	cfg := sessionTestConfig(func(context.Context, string) error { return ErrSessionEnded })
	cfg.StudioRole = func(string) (string, bool) { return "", false }
	res := ResolveAccess(sessionTestRequest(jwt.MapClaims{"sub": "u1", "session_id": "s1"}), cfg)
	if refusalStatus(res) != http.StatusUnauthorized {
		t.Fatalf("a signed-out user must see 401, not 403, got %d", refusalStatus(res))
	}
}

// A relayed call skips the session check only when its claims carry the marker and the gateway
// admitted that exact bearer as a proven relayed call.
func TestResolveAccessSkipsTheSessionCheckOnlyForAProvenRelayedCall(t *testing.T) {
	ended := func(context.Context, string) error { return ErrSessionEnded }
	for name, c := range map[string]struct {
		marked, admitted bool
		allowed          bool
	}{
		"marked and admitted": {true, true, true},
		"marked only":         {true, false, false},
		"admitted only":       {false, true, false},
	} {
		claims := jwt.MapClaims{"sub": "u1", mcpproof.ModeClaim: "studio"}
		if c.marked {
			claims[mcpproof.RelayClaim] = true
		}
		req := sessionTestRequest(claims)
		req.Header.Set(ActingModeHeader, "studio")
		if c.admitted {
			req = req.WithContext(mcpproof.WithRelayed(req.Context(), extractBearerToken(req)))
		}
		if got := ResolveAccess(req, sessionTestConfig(ended)).Allowed; got != c.allowed {
			t.Errorf("%s: allowed %v, want %v", name, got, c.allowed)
		}
	}
}
