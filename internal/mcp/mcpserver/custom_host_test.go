package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/modes"
)

const customHost = "api.acme.test"

// requestOn is a request for the tenant that arrived on host.
func requestOn(host string, tenant Tenant, path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "https://"+host+path, nil)
	r.Header.Set(modes.TenantHeader, string(tenant))
	return r
}

func TestOriginComesFromTheRequestHostAndIssuerFromTheProject(t *testing.T) {
	h := HeaderTenancy{OriginTemplate: originTemplate, GatewayTemplate: "http://gw.test/{tenant}", Hosts: func(Tenant) string { return "https://" + customHost }}
	p, err := h.Project(requestOn(customHost, testTenant, "/mcp/v1"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Origin != "https://"+customHost {
		t.Fatalf("origin = %q, want the request host", p.Origin)
	}
	if p.Issuer != "https://proj1.example.test/auth/v1" {
		t.Fatalf("issuer = %q, want the project's own", p.Issuer)
	}
}

func TestFixedTenancyTakesOriginFromTheRequestHostToo(t *testing.T) {
	fixed := FixedTenancy{Tenant: "mine", Origin: "https://mine.example.test", Gateway: "http://gw.test", Hosts: "https://" + customHost}
	p, err := fixed.Project(requestOn(customHost, "mine", "/mcp/v1"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Origin != "https://"+customHost || p.Issuer != "https://mine.example.test/auth/v1" {
		t.Fatalf("origin %q issuer %q", p.Origin, p.Issuer)
	}
}

func TestClaimsAreCheckedAgainstTheIssuerNotTheOrigin(t *testing.T) {
	p := Project{Tenant: testTenant, Origin: "https://" + customHost, Issuer: "https://proj1.example.test/auth/v1"}
	claims := func(iss string) string {
		c := claimsFor(testTenant, "u1")
		c["aud"] = []string{p.Resource()}
		c["iss"] = iss
		return sign(t, testTenant, c)
	}
	if _, err := checkClaims(claims(p.Issuer), p, time.Now()); err != nil {
		t.Fatalf("platform issuer with the custom domain resource must pass: %v", err)
	}
	if _, err := checkClaims(claims(p.Origin+"/auth/v1"), p, time.Now()); err == nil {
		t.Fatal("an issuer built from the request host must be refused")
	}
}

func TestMetadataNamesTheIssuerAsAuthorizationServer(t *testing.T) {
	p := Project{Origin: "https://" + customHost, Issuer: "https://proj1.example.test/auth/v1"}
	doc := p.ProtectedResourceMetadata()
	if len(doc.AuthorizationServers) != 1 || doc.AuthorizationServers[0] != p.Issuer {
		t.Fatalf("authorization_servers = %v", doc.AuthorizationServers)
	}
	if doc.Resource != "https://"+customHost+MCPPath {
		t.Fatalf("resource = %q", doc.Resource)
	}
}

func TestStudioPathsAnswerOnlyOnThePlatformHost(t *testing.T) {
	g := newFakeGateway(t, map[string]string{"proj1/u1": "admin"})
	h, err := Handler(testDeps(g, &recordingAuditor{}))
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{MCPPath, metadataPath, metadataPath + MCPPath}
	for _, path := range paths {
		for _, tc := range []struct {
			host string
			want func(int) bool
			desc string
		}{
			{"proj1.example.test", func(s int) bool { return s != http.StatusNotFound }, "not 404 on the platform host"},
			{customHost, func(s int) bool { return s == http.StatusNotFound }, "404 on a custom domain"},
		} {
			rec := httptest.NewRecorder()
			r := requestOn(tc.host, testTenant, path)
			r.Header.Set("Authorization", "Bearer "+mintFor(t, testTenant, "u1"))
			before := g.callCount()
			h.ServeHTTP(rec, r)
			if tc.host == customHost && g.callCount() != before {
				t.Errorf("%s on %s reached a gateway", path, tc.host)
			}
			if !tc.want(rec.Code) {
				t.Errorf("%s on %s: status %d, want %s", path, tc.host, rec.Code, tc.desc)
			}
		}
	}
}

// onPlatformHost serves h as Kong would for a request on the project's platform host: a request
// that arrived on the test server's loopback address is given the Host of the project its tenancy
// names. A request that sets its own Host keeps it.
func onPlatformHost(d Deps, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "127.0.0.1:") {
			bare := r.Clone(r.Context())
			bare.Host = ""
			if p, err := d.Tenancy.Project(bare); err == nil {
				r.Host = hostOf(p.Origin)
			}
		}
		// A non-loopback Host on a loopback listener trips the SDK's DNS rebinding guard.
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, nil)))
	})
}

func TestAHostNotOnTheProjectsListFallsBackToThePlatformOrigin(t *testing.T) {
	platform := "https://proj1.example.test"
	listed := []string{"https://" + customHost}
	for _, host := range []string{"evil.example", "evil.example:443", "api.acme.test.evil.example", "proj2.example.test"} {
		h := HeaderTenancy{OriginTemplate: originTemplate, GatewayTemplate: "http://gw.test/{tenant}", Hosts: func(Tenant) string { return JoinHosts(listed...) }}
		p, err := h.Project(requestOn(host, testTenant, "/mcp/v1"))
		if err != nil {
			t.Fatal(err)
		}
		if p.Origin != platform {
			t.Errorf("Host %q gave origin %q, want the platform origin", host, p.Origin)
		}
		fixed := FixedTenancy{Tenant: testTenant, Origin: platform, Gateway: "http://gw.test", Hosts: JoinHosts(listed...)}
		if p, _ := fixed.Project(requestOn(host, testTenant, "/mcp/v1")); p.Origin != platform {
			t.Errorf("fixed: Host %q gave origin %q, want the platform origin", host, p.Origin)
		}
	}
}

func TestAListedHostIsTheOriginWhateverItsSpelling(t *testing.T) {
	listed := []string{"https://" + customHost + "/mcp/v1"}
	h := HeaderTenancy{OriginTemplate: originTemplate, GatewayTemplate: "http://gw.test/{tenant}", Hosts: func(Tenant) string { return JoinHosts(listed...) }}
	for _, host := range []string{customHost, "API.Acme.Test", customHost + ":443"} {
		p, err := h.Project(requestOn(host, testTenant, "/mcp/v1"))
		if err != nil {
			t.Fatal(err)
		}
		if p.Origin != "https://"+customHost {
			t.Errorf("Host %q gave origin %q", host, p.Origin)
		}
	}
}

// A source of hosts that needs the request (to ask the project's gateway) is asked only for a request
// that did not arrive on the platform host, and what it lists is what the request's origin may be.
func TestRequestHostsDecideTheOriginOfACustomHostRequest(t *testing.T) {
	asked := 0
	var gotGateway string
	h := HeaderTenancy{
		OriginTemplate: originTemplate, GatewayTemplate: "http://gw.test/{tenant}",
		RequestHosts: func(_ *http.Request, _ Tenant, gateway string) string {
			asked++
			gotGateway = gateway
			return "https://" + customHost
		},
	}
	p, err := h.Project(requestOn(customHost, testTenant, "/mcp/v1"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Origin != "https://"+customHost || p.Hosts != "https://"+customHost || asked != 1 || gotGateway != "http://gw.test/"+string(testTenant) {
		t.Fatalf("origin %q hosts %q asked %d gateway %q", p.Origin, p.Hosts, asked, gotGateway)
	}
	if !p.OwnsOrigin() {
		t.Fatal("a listed host must be owned")
	}

	platform, err := h.Project(requestOn("proj1.example.test", testTenant, "/mcp/v1"))
	if err != nil || platform.Origin != "https://proj1.example.test" {
		t.Fatalf("platform request: %v %q", err, platform.Origin)
	}
	if asked != 1 {
		t.Fatal("a request on the platform host must not ask for the hosts")
	}
}

func TestAnUnlistedHostFallsBackToThePlatformOrigin(t *testing.T) {
	h := HeaderTenancy{
		OriginTemplate: originTemplate, GatewayTemplate: "http://gw.test/{tenant}",
		RequestHosts: func(*http.Request, Tenant, string) string { return "https://other.acme.test" },
	}
	p, err := h.Project(requestOn(customHost, testTenant, "/mcp/v1"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Origin != "https://proj1.example.test" {
		t.Fatalf("origin = %q, want the platform origin", p.Origin)
	}
}
