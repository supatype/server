package mcpserver

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/studioauth"
)

func permsFor(role string) (studioauth.StudioPermissions, bool) {
	return studioauth.PermissionsForRole(role)
}

func requestWithTenant(value string, set bool) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Host = "" // no host: the platform origin stands
	if set {
		r.Header.Set(modes.TenantHeader, value)
	}
	return r
}

func TestHeaderTenancy(t *testing.T) {
	h := HeaderTenancy{OriginTemplate: "https://{tenant}.supatype.io/", GatewayTemplate: "http://supatype-server.project-{tenant}.svc:9999"}
	cases := []struct {
		name    string
		value   string
		set     bool
		want    Tenant
		wantErr error
	}{
		{"plain ref", "proj1", true, "proj1", nil},
		{"with dash", "proj-2", true, "proj-2", nil},
		{"longest", strings.Repeat("a", 63), true, Tenant(strings.Repeat("a", 63)), nil},
		{"absent", "", false, "", ErrNoTenant},
		{"blank", "", true, "", ErrNoTenant},
		{"padded", " proj1 ", true, "", ErrBadTenant},
		{"uppercase", "Proj1", true, "", ErrBadTenant},
		{"underscore", "proj_1", true, "", ErrBadTenant},
		{"path traversal", "../other", true, "", ErrBadTenant},
		{"slash", "a/b", true, "", ErrBadTenant},
		{"dot", "a.evil.test", true, "", ErrBadTenant},
		{"at sign", "a@evil.test", true, "", ErrBadTenant},
		{"too long", strings.Repeat("a", 64), true, "", ErrBadTenant},
		{"leading dash", "-a", true, "", ErrBadTenant},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := h.Project(requestWithTenant(tc.value, tc.set))
			if !errors.Is(err, tc.wantErr) || got.Tenant != tc.want {
				t.Fatalf("got (%q, %v), want (%q, %v)", got.Tenant, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestHeaderTenancyFillsTheTemplates(t *testing.T) {
	h := HeaderTenancy{OriginTemplate: "https://{tenant}.supatype.io/", GatewayTemplate: "http://supatype-server.project-{tenant}.svc:9999"}
	p, err := h.Project(requestWithTenant("abc", true))
	if err != nil {
		t.Fatal(err)
	}
	want := Project{Tenant: "abc", Origin: "https://abc.supatype.io", Issuer: "https://abc.supatype.io/auth/v1", Gateway: "http://supatype-server.project-abc.svc:9999"}
	if p != want {
		t.Fatalf("project = %+v, want %+v", p, want)
	}
	if p.Resource() != "https://abc.supatype.io/mcp" || p.Issuer != "https://abc.supatype.io/auth/v1" {
		t.Fatalf("resource %q issuer %q", p.Resource(), p.Issuer)
	}
}

func TestFixedTenancyIgnoresTheHeader(t *testing.T) {
	fixed := projectOf("mine")
	got, err := FixedTenancy(fixed).Project(requestWithTenant("someone-else", true))
	if err != nil || got != fixed {
		t.Fatalf("got (%+v, %v), want %+v", got, err, fixed)
	}
}

func TestTenantHeadersOfCopiesOnlyKongHeaders(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	for k, vs := range kongHeaders(testTenant) {
		r.Header[k] = vs
	}
	r.Header.Set("Authorization", "Bearer x")
	r.Header.Set("X-Forwarded-Host", "proj2.example.test")
	got := tenantHeadersOf(r)
	if len(got) != 3 || got.Get(modes.TenantSigHeader) != kongSig(testTenant) || got.Get(projectHeader) != string(testTenant) {
		t.Fatalf("forwarded = %v, want exactly the three Kong tenant headers", got)
	}
}
