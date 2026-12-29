package appmcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/modes"
)

func resourceNameOf(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, onHost("proj1.example.test", MetadataPath))
	if rec.Code != http.StatusOK {
		t.Fatalf("metadata status %d %s", rec.Code, rec.Body.String())
	}
	var doc struct {
		ResourceName string `json:"resource_name"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.ResourceName
}

func TestMetadataNamesTheResourceAfterTheApp(t *testing.T) {
	g, h := headerRig(t)
	g.origins = `{"origins":[],"name":"Acme Tasks"}`
	if got := resourceNameOf(t, h); got != "Acme Tasks" {
		t.Fatalf("resource_name = %q, want the app's name", got)
	}
	g.origins = `{"origins":[],"name":"Renamed"}`
	if got := resourceNameOf(t, h); got != "Acme Tasks" {
		t.Fatalf("resource_name = %q, want the cached name", got)
	}
	if n := len(g.seen("/app-mcp/origins")); n != 1 {
		t.Fatalf("gateway asked %d times, want 1", n)
	}
}

func TestMetadataKeepsTheFallbackNameWhenTheAppHasNone(t *testing.T) {
	_, h := headerRig(t)
	if got := resourceNameOf(t, h); got != "Supatype app MCP" {
		t.Fatalf("resource_name = %q, want the fallback", got)
	}
}

func TestAFailingGatewayNeverBlocksTheMetadataAndIsRetried(t *testing.T) {
	g, h := headerRig(t)
	g.originsStatus = http.StatusInternalServerError
	if got := resourceNameOf(t, h); got != "Supatype app MCP" {
		t.Fatalf("resource_name = %q, want the fallback", got)
	}
	g.originsStatus, g.origins = 200, `{"origins":[],"name":"Acme Tasks"}`
	if got := resourceNameOf(t, h); got != "Acme Tasks" {
		t.Fatalf("after the gateway recovers resource_name = %q", got)
	}
}

func TestANameIsKeptPerProject(t *testing.T) {
	g := newFakeGateway(t)
	g.origins = `{"origins":[],"name":" Spaced "}`
	up := mcpserver.HTTPUpstream{Timeout: 5 * time.Second, Keys: mcpserver.FixedGatewayKey(gatewayKey)}
	src := newAboutSource(up, nil)
	r := httptest.NewRequest(http.MethodGet, "https://x.example.test"+MetadataPath, nil)
	r.Header.Set(modes.TenantHeader, "a")
	a := mcpserver.Project{Tenant: "a", Gateway: g.srv.URL}
	if got := src.of(r, a).name; got != "Spaced" {
		t.Fatalf("name = %q, want it trimmed", got)
	}
	g.origins = `{"origins":[],"name":"Other"}`
	if got := src.of(r, mcpserver.Project{Tenant: "b", Gateway: g.srv.URL}).name; got != "Other" {
		t.Fatalf("name = %q, want a separate entry for another project", got)
	}
}
