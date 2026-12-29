package appmcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/modes"
)

const customDomain = "api.acme.test"

// headerRig is the app MCP under header tenancy, with the hosts source the service uses, in front of
// the fake gateway.
func headerRig(t *testing.T) (*fakeGateway, http.Handler) {
	t.Helper()
	g := newFakeGateway(t)
	up := mcpserver.HTTPUpstream{Timeout: 5 * time.Second, Keys: mcpserver.FixedGatewayKey(gatewayKey)}
	h, err := Handler(Deps{
		Tenancy: mcpserver.HeaderTenancy{
			OriginTemplate: "https://{tenant}.example.test", GatewayTemplate: g.srv.URL,
			RequestHosts: OriginsSource(up, nil),
		},
		Verify: up, Data: up, Audit: &recordingAuditor{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return g, h
}

func onHost(host, path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "https://"+host+path, nil)
	r.Header.Set(modes.TenantHeader, string(testTenant))
	return r
}

func resourceOf(t *testing.T, h http.Handler, host string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, onHost(host, MetadataPath))
	if rec.Code != http.StatusOK {
		t.Fatalf("metadata status %d %s", rec.Code, rec.Body.String())
	}
	var doc struct {
		Resource string `json:"resource"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Resource
}

func TestMetadataOnACustomDomainNamesItWhenTheGatewayListsIt(t *testing.T) {
	g, h := headerRig(t)
	g.origins = `{"origins":["https://` + customDomain + `"]}`
	if got := resourceOf(t, h, customDomain); got != "https://"+customDomain+"/mcp/v1" {
		t.Fatalf("resource = %q, want the custom domain's", got)
	}
	reqs := g.seen("/app-mcp/origins")
	if len(reqs) != 2 || !reqs[0].Proved || reqs[0].Auth != "" || !reqs[1].Proved || reqs[1].Auth != "" {
		t.Fatalf("origins calls %+v, want two proven calls with no token (the hosts, and the app name)", reqs)
	}
	// A second request is served from the cache.
	resourceOf(t, h, customDomain)
	if n := len(g.seen("/app-mcp/origins")); n != 2 {
		t.Fatalf("origins asked %d times, want it cached", n)
	}
}

func TestMetadataOnACustomDomainFallsBackToThePlatformWhenNotListed(t *testing.T) {
	g, h := headerRig(t)
	g.origins = `{"origins":["https://other.acme.test"]}`
	if got := resourceOf(t, h, customDomain); got != testOrigin+"/mcp/v1" {
		t.Fatalf("resource = %q, want the platform's", got)
	}
}

func TestAFailedOriginsCallFallsBackAndIsNotRemembered(t *testing.T) {
	g, h := headerRig(t)
	g.originsStatus = http.StatusForbidden
	if got := resourceOf(t, h, customDomain); got != testOrigin+"/mcp/v1" {
		t.Fatalf("resource = %q, want the platform's", got)
	}
	g.originsStatus, g.origins = 200, `{"origins":["https://`+customDomain+`"]}`
	if got := resourceOf(t, h, customDomain); got != "https://"+customDomain+"/mcp/v1" {
		t.Fatalf("after the gateway recovers resource = %q, want the custom domain's", got)
	}
}

// The first, unauthenticated request on a custom domain is challenged with that domain's metadata.
func TestTheFirstChallengeOnACustomDomainNamesItsMetadata(t *testing.T) {
	g, h := headerRig(t)
	g.origins = `{"origins":["https://` + customDomain + `"]}`
	req := httptest.NewRequest(http.MethodPost, "https://"+customDomain+Path, strings.NewReader(initializeBody))
	req.Header.Set(modes.TenantHeader, string(testTenant))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	want := "https://" + customDomain + MetadataPath
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("WWW-Authenticate"), want) {
		t.Fatalf("status %d challenge %q, want 401 naming %s", rec.Code, rec.Header().Get("WWW-Authenticate"), want)
	}
}

func TestAPlatformHostRequestNeverAsksForHosts(t *testing.T) {
	g, h := headerRig(t)
	if got := resourceOf(t, h, "proj1.example.test"); got != testOrigin+"/mcp/v1" {
		t.Fatalf("resource = %q", got)
	}
	// The one call is the app name, which the metadata reads. The hosts are not asked for.
	if n := len(g.seen("/app-mcp/origins")); n != 1 {
		t.Fatalf("origins asked %d times on the platform host, want only the name read", n)
	}
}

func signInServersOf(t *testing.T, h http.Handler, host string) []string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, onHost(host, MetadataPath))
	var doc struct {
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("status %d: %v", rec.Code, err)
	}
	return doc.AuthorizationServers
}

// A client on a custom domain signs in there, once the project's server answers as an issuer on it. A
// server that does not say so yet would name another issuer in its own document, which clients refuse.
func TestMetadataSendsAClientToSignInOnItsOwnDomain(t *testing.T) {
	const listed = `{"origins":["https://` + customDomain + `"]`
	for _, tc := range []struct{ name, origins, host, want string }{
		{"on the custom domain", listed + `,"signin_on_origin":true}`, customDomain, "https://" + customDomain + "/auth/v1"},
		{"with an older project server", listed + `}`, customDomain, testOrigin + "/auth/v1"},
		{"on the platform host", listed + `,"signin_on_origin":true}`, "proj1.example.test", testOrigin + "/auth/v1"},
		{"on a host that is not the project's", listed + `,"signin_on_origin":true}`, "evil.test", testOrigin + "/auth/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, h := headerRig(t)
			g.origins = tc.origins
			if got := signInServersOf(t, h, tc.host); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("authorization_servers = %v, want %s", got, tc.want)
			}
		})
	}
}
