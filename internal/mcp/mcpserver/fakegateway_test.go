package mcpserver

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/studioauth"
)

const (
	testTenant  Tenant = "proj1"
	otherTenant Tenant = "proj2"
	// originTemplate is the public origin of every test project.
	originTemplate = "https://{tenant}.example.test"
)

// projectOf is a test project whose gateway is not a real server, for tests
// that never make an HTTP call.
func projectOf(t Tenant) Project {
	origin := fillTemplate(originTemplate, string(t))
	return Project{Tenant: t, Origin: origin, Issuer: issuerOf(origin), Gateway: "http://gateway.test/" + string(t)}
}

// jwtSecret is each test project's own signing secret, which only its gateway holds.
func jwtSecret(t Tenant) string { return "jwt-secret-of-" + string(t) + "-padded-to-32-bytes" }

// kongSig is the signature Kong puts on a tenant header, with a key of that tenant's own.
func kongSig(t Tenant) string {
	mac := hmac.New(sha256.New, []byte("kong-key-of-"+string(t)))
	mac.Write([]byte(t))
	return hex.EncodeToString(mac.Sum(nil))
}

// kongHeaders are the headers Kong sets on a request it routed for the tenant.
func kongHeaders(t Tenant) http.Header {
	return http.Header{
		modes.TenantHeader:    {string(t)},
		modes.TenantSigHeader: {kongSig(t)},
		projectHeader:         {string(t)},
	}
}

// claimsFor are the claims of an MCP access token the tenant's auth issues for sub.
func claimsFor(t Tenant, sub string) jwt.MapClaims {
	p := projectOf(t)
	return jwt.MapClaims{
		"sub": sub, "aud": []string{p.Resource()}, "iss": p.Issuer, "client_id": "client-1",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
	}
}

// sign signs claims with the tenant's own secret.
func sign(t *testing.T, secretOf Tenant, claims jwt.MapClaims) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(jwtSecret(secretOf)))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return signed
}

// mintFor is a good token for sub in the tenant.
func mintFor(t *testing.T, tenant Tenant, sub string) string {
	return sign(t, tenant, claimsFor(tenant, sub))
}

// fakeGateway stands in for every tenant's gateway at once: a request to
// /<tenant>/... is answered as that tenant's gateway would, checking the Kong
// signature with the tenant's key and the token with the tenant's secret.
type fakeGateway struct {
	srv *httptest.Server
	mu  sync.Mutex
	// members maps "<tenant>/<sub>" to a Studio role.
	members map[string]string
	// perms overrides the capability set answered for a role.
	perms map[string]studioauth.StudioPermissions
	// models is each tenant's /studio/models answer.
	models map[Tenant]string
	// force, when set, is the status every request is answered with.
	force int
	calls []string
}

func newFakeGateway(t *testing.T, members map[string]string) *fakeGateway {
	t.Helper()
	g := &fakeGateway{members: members, perms: map[string]studioauth.StudioPermissions{}, models: map[Tenant]string{}}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGateway) tenancy() HeaderTenancy {
	return HeaderTenancy{OriginTemplate: originTemplate, GatewayTemplate: g.srv.URL + "/{tenant}", Hosts: func(Tenant) string { return "https://" + customHost }}
}

func (g *fakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	tenant, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	g.mu.Lock()
	g.calls = append(g.calls, tenant+" /"+path)
	force := g.force
	g.mu.Unlock()
	if force != 0 {
		w.WriteHeader(force)
		return
	}
	sub, status := g.admit(Tenant(tenant), r)
	if status != http.StatusOK {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]bool{"allowed": false})
		return
	}
	g.answer(w, Tenant(tenant), "/"+path, sub)
}

// admit checks a request the way a managed gateway does: the Kong signature
// for its own tenant, then the token against its own secret, then membership.
func (g *fakeGateway) admit(tenant Tenant, r *http.Request) (string, int) {
	sig := r.Header.Get(modes.TenantSigHeader)
	if r.Header.Get(modes.TenantHeader) != string(tenant) || !hmac.Equal([]byte(sig), []byte(kongSig(tenant))) {
		return "", http.StatusUnauthorized
	}
	raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return []byte(jwtSecret(tenant)), nil },
		jwt.WithValidMethods([]string{"HS256"}))
	if err != nil {
		return "", http.StatusUnauthorized
	}
	sub, _ := claims["sub"].(string)
	if _, ok := g.role(tenant, sub); !ok {
		return "", http.StatusForbidden
	}
	return sub, http.StatusOK
}

func (g *fakeGateway) role(tenant Tenant, sub string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	role, ok := g.members[string(tenant)+"/"+sub]
	return role, ok
}

func (g *fakeGateway) answer(w http.ResponseWriter, tenant Tenant, path, sub string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch path {
	case verifyPath:
		role := g.members[string(tenant)+"/"+sub]
		perms, ok := g.perms[role]
		if !ok {
			perms, _ = studioauth.PermissionsForRole(role)
		}
		_ = json.NewEncoder(w).Encode(verifyAnswer{Allowed: true, Role: role, Sub: sub, Permissions: &perms})
	case modelsPath:
		body := g.models[tenant]
		if body == "" {
			body = "{}"
		}
		_, _ = w.Write([]byte(body))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// callsTo lists the calls made to the tenant's gateway, as paths.
func (g *fakeGateway) callsTo(tenant Tenant) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, c := range g.calls {
		if t, path, _ := strings.Cut(c, " "); t == string(tenant) {
			out = append(out, path)
		}
	}
	return out
}

func (g *fakeGateway) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.calls)
}

// recordingSchema counts every read of the schema.
type recordingSchema struct {
	StaticSchemaSource
	mu    sync.Mutex
	reads []Tenant
}

func (r *recordingSchema) record(t Tenant) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads = append(r.reads, t)
}

func (r *recordingSchema) Models(ctx context.Context, c Caller) ([]ModelSummary, error) {
	r.record(c.Tenant)
	return r.StaticSchemaSource.Models(ctx, c)
}

func (r *recordingSchema) Model(ctx context.Context, c Caller, name string) (ModelDetail, error) {
	r.record(c.Tenant)
	return r.StaticSchemaSource.Model(ctx, c, name)
}

func (r *recordingSchema) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reads)
}

// recordingUsage counts metered calls per tenant.
type recordingUsage struct {
	mu     sync.Mutex
	counts map[Tenant]int
}

func (r *recordingUsage) Count(t Tenant) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counts == nil {
		r.counts = map[Tenant]int{}
	}
	r.counts[t]++
}

func (r *recordingUsage) snapshot() map[Tenant]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[Tenant]int{}
	for k, v := range r.counts {
		out[k] = v
	}
	return out
}
