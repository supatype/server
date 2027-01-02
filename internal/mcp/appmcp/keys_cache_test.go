package appmcp

import (
	"errors"
	"net/http"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/mcpproof"
)

func keyIdentity(origin string) mcpserver.Identity {
	return mcpserver.Identity{Project: mcpserver.Project{Tenant: testTenant, Origin: origin, Issuer: testOrigin + "/auth/v1", Gateway: "http://gw.test"}}
}

// The exchanged token is for one app resource, so a token cached for one origin must not answer a
// request on another.
func TestAnExchangedTokenIsCachedPerResource(t *testing.T) {
	r := newRig(t, nil)
	r.gw.keyToken = token(t, "u1", func(c jwt.MapClaims) { c["client_id"] = "api-key:k1" })
	up := mcpserver.HTTPUpstream{Timeout: 5 * time.Second, Keys: mcpserver.FixedGatewayKey(gatewayKey)}
	k := newKeyExchanger(up, time.Now)
	id := keyIdentity(testOrigin)
	id.Gateway = r.gw.srv.URL
	if _, err := k.exchange(t.Context(), id, goodAPIKey); err != nil {
		t.Fatal(err)
	}
	other := keyIdentity("https://api.acme.test")
	other.Gateway = r.gw.srv.URL
	if _, err := k.exchange(t.Context(), other, goodAPIKey); err != nil {
		t.Fatal(err)
	}
	if n := len(r.gw.seen("/app-mcp/auth/key")); n != 2 {
		t.Fatalf("%d exchanges, want one per resource", n)
	}
}

// A working key is remembered for ten seconds, which is the longest a deleted key keeps working.
func TestADeletedKeyStopsWorkingAfterTenSeconds(t *testing.T) {
	r := newRig(t, nil)
	r.gw.keyToken = token(t, "u1", func(c jwt.MapClaims) { c["client_id"] = "api-key:k1" })
	now := time.Now()
	clock := func() time.Time { return now }
	up := mcpserver.HTTPUpstream{Timeout: 5 * time.Second, Keys: mcpserver.FixedGatewayKey(gatewayKey)}
	k := newKeyExchanger(up, clock)
	id := keyIdentity(testOrigin)
	id.Gateway = r.gw.srv.URL
	if _, err := k.exchange(t.Context(), id, goodAPIKey); err != nil {
		t.Fatal(err)
	}
	r.gw.keyStatus = http.StatusUnauthorized
	now = now.Add(9 * time.Second)
	if _, err := k.exchange(t.Context(), id, goodAPIKey); err != nil {
		t.Fatalf("the key was asked about again within ten seconds: %v", err)
	}
	now = now.Add(2 * time.Second)
	if _, err := k.exchange(t.Context(), id, goodAPIKey); !errors.Is(err, mcpserver.ErrTokenRefused) {
		t.Fatalf("a deleted key after eleven seconds = %v, want it refused", err)
	}
	if n := len(r.gw.seen("/app-mcp/auth/key")); n != 2 {
		t.Fatalf("%d exchanges, want 2", n)
	}
}

// A refused key is remembered briefly, so retrying a bad key does not reach the gateway each time.
func TestARefusedKeyIsNotAskedAgainWithinThirtySeconds(t *testing.T) {
	r := newRig(t, nil)
	r.gw.keyStatus = http.StatusUnauthorized
	now := time.Now()
	clock := func() time.Time { return now }
	up := mcpserver.HTTPUpstream{Timeout: 5 * time.Second, Keys: mcpserver.FixedGatewayKey(gatewayKey)}
	k := newKeyExchanger(up, clock)
	id := keyIdentity(testOrigin)
	id.Gateway = r.gw.srv.URL
	for i := 0; i < 5; i++ {
		if _, err := k.exchange(t.Context(), id, goodAPIKey); err == nil {
			t.Fatal("a refused key was exchanged")
		}
	}
	if n := len(r.gw.seen("/app-mcp/auth/key")); n != 1 {
		t.Fatalf("%d gateway calls for 5 attempts with a refused key, want 1", n)
	}
	now = now.Add(31 * time.Second)
	_, _ = k.exchange(t.Context(), id, goodAPIKey)
	if n := len(r.gw.seen("/app-mcp/auth/key")); n != 2 {
		t.Fatalf("%d gateway calls after the entry expired, want 2", n)
	}
	// A gateway error is not a refusal and is not remembered.
	r.gw.keyStatus = http.StatusInternalServerError
	now = now.Add(31 * time.Second)
	_, _ = k.exchange(t.Context(), id, goodAPIKey)
	_, _ = k.exchange(t.Context(), id, goodAPIKey)
	if n := len(r.gw.seen("/app-mcp/auth/key")); n != 4 {
		t.Fatalf("%d gateway calls, want an error asked again each time (4)", n)
	}
}

func TestTheExchangeCarriesTheClientAddressAndTheLastForwardedEntryIsTheOneTrusted(t *testing.T) {
	r := newRig(t, nil)
	r.gw.keyToken = token(t, "u1", func(c jwt.MapClaims) { c["client_id"] = "api-key:k1" })
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/mcp/v1", nil)
	req.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.9")
	if got := clientIPOf(req); got != "203.0.113.9" {
		t.Fatalf("client ip = %q, want the entry the proxy appended", got)
	}
	req.Header.Del("X-Forwarded-For")
	req.RemoteAddr = "198.51.100.4:5555"
	if got := clientIPOf(req); got != "198.51.100.4" {
		t.Fatalf("client ip = %q, want the connection's", got)
	}
	up := mcpserver.HTTPUpstream{Timeout: 5 * time.Second, Keys: mcpserver.FixedGatewayKey(gatewayKey)}
	id := keyIdentity(testOrigin)
	id.Gateway = r.gw.srv.URL
	id.ClientIP = "203.0.113.9"
	if _, err := newKeyExchanger(up, time.Now).exchange(t.Context(), id, goodAPIKey); err != nil {
		t.Fatal(err)
	}
	seen := r.gw.seen("/app-mcp/auth/key")
	if len(seen) != 1 || seen[0].Header.Get(mcpproof.ClientIPHeader) != "203.0.113.9" {
		t.Fatalf("exchange header = %v", seen)
	}
}
