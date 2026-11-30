package appmcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// A token whose audience is a third party's address, replayed to this MCP with that address as the
// Host, must not be admitted: the Host picks no audience.
func TestATokenForAForeignHostIsRefusedWhateverTheHostHeaderSays(t *testing.T) {
	r := newRig(t, nil)
	h, err := Handler(Deps{
		Tenancy: mcpserver.FixedTenancy{Tenant: testTenant, Origin: testOrigin, Gateway: r.gw.srv.URL},
		Verify:  mcpserver.HTTPUpstream{Keys: mcpserver.FixedGatewayKey(gatewayKey)},
		Data:    mcpserver.HTTPUpstream{Keys: mcpserver.FixedGatewayKey(gatewayKey)},
		Audit:   r.audit,
	})
	if err != nil {
		t.Fatal(err)
	}
	tok := token(t, "u1", func(c jwt.MapClaims) { c["aud"] = []string{"https://evil.example/mcp/v1"} })
	req := httptest.NewRequest(http.MethodPost, "https://evil.example/mcp/v1", strings.NewReader(initializeBody))
	req.Host = "evil.example"
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	before := r.gw.total()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
	if r.gw.total() != before {
		t.Fatal("a refused token must not reach the gateway")
	}
}

func TestClaimsAreRefusedForAnOriginTheProjectDoesNotOwn(t *testing.T) {
	e := &endpoint{d: Deps{Clock: time.Now}}
	p := mcpserver.Project{Tenant: testTenant, Origin: "https://evil.example", Issuer: testOrigin + "/auth/v1"}
	tok := token(t, "u1", func(c jwt.MapClaims) { c["aud"] = []string{"https://evil.example/mcp/v1"} })
	if _, err := e.checkClaims(tok, p); err == nil {
		t.Fatal("an origin that is neither the platform origin nor a listed host must be refused")
	}
	p.Hosts = "https://evil.example"
	if _, err := e.checkClaims(tok, p); err != nil {
		t.Fatalf("a listed host must pass: %v", err)
	}
}
