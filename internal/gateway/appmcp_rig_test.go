package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
)

const (
	appOrigin    = "https://proj-abc.example"
	appResource  = appOrigin + "/mcp/v1"
	appIssuer    = appOrigin + "/auth/v1"
	appSessionID = "11111111-1111-1111-1111-111111111111"
)

// appManifest is a project that exposes Task (read, create, update) and Note (read only).
func appManifest() *proxy.RouteManifest {
	return &proxy.RouteManifest{
		Schema:   "public",
		Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceFunctions: true, proxy.ServiceRealtime: true}),
		MCPApp: &proxy.AppMCP{
			Enabled:      true,
			Name:         "Acme Tasks",
			Instructions: "Manage the signed-in user's tasks.",
			Models: []proxy.AppMCPModel{
				{
					Model: "Task", Schema: "public", Table: "task", Description: "A to-do item",
					ToolPrefix: "task", Operations: []string{"read", "create", "update"}, Key: []string{"id"},
					Fields: []proxy.AppMCPField{
						{Name: "id", Type: "uuid", Readable: true},
						{Name: "title", Type: "text", Readable: true, Writable: true, Required: true},
						{Name: "status", Type: "text", Readable: true, Writable: true, Enum: []string{"open", "done"}},
						{Name: "due_on", Type: "date", Readable: true, Writable: true},
						{Name: "created_at", Type: "timestamptz", Readable: true},
					},
				},
				{
					Model: "Note", Schema: "public", Table: "note", Operations: []string{"read"}, Key: []string{"id"},
					Fields: []proxy.AppMCPField{{Name: "id", Type: "uuid", Readable: true}, {Name: "body", Type: "text", Readable: true}},
				},
			},
		},
	}
}

// fakeSessions is the session check: a session is live unless it is listed as ended.
type fakeSessions struct {
	mu    sync.Mutex
	ended map[string]bool
	err   error
	calls []string
}

func (f *fakeSessions) check(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, id)
	if f.err != nil {
		return f.err
	}
	if f.ended[id] {
		return studioauth.ErrSessionEnded
	}
	return nil
}

func (f *fakeSessions) called() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// fakeKeys is the key table.
type fakeKeys struct {
	mu    sync.Mutex
	keys  map[string]MCPKey // by hex of the hash the gateway looked up
	used  []string
	asked [][]byte
}

func (f *fakeKeys) UseKey(_ context.Context, hash []byte, _ time.Time) (MCPKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, hash)
	k, ok := f.keys[string(hash)]
	if !ok || k.RevokedAt != nil {
		return MCPKey{}, ErrMCPKeyNotFound
	}
	f.used = append(f.used, k.ID)
	return k, nil
}

func (f *fakeKeys) add(raw string, k MCPKey) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.keys == nil {
		f.keys = map[string]MCPKey{}
	}
	f.keys[string(hashMCPKey(raw))] = k
}

type appRig struct {
	*rig
	sessions *fakeSessions
	keys     *fakeKeys
}

func newAppRig(t *testing.T, manifest *proxy.RouteManifest) *appRig {
	t.Helper()
	a := &appRig{sessions: &fakeSessions{}, keys: &fakeKeys{}}
	a.rig = newRigWith(t, "dev", manifest,
		[]DepsOption{WithAppMCP(a.keys, appIssuer), WithSessionCheck(a.sessions.check)}, withMCPKey)
	return a
}

// appClaims is the app MCP token's claims, adjustable.
func appClaims(mutate ...func(jwt.MapClaims)) jwt.MapClaims {
	c := jwt.MapClaims{
		"sub": "user-1", "email": "u1@example.com", "role": "authenticated", "aud": []string{appResource},
		"iss": appIssuer, "scope": "mcp:read mcp:write", "session_id": appSessionID, "client_id": "client-1",
		"app_metadata": map[string]any{"provider": "email"}, "exp": time.Now().Add(10 * time.Minute).Unix(),
	}
	for _, m := range mutate {
		m(c)
	}
	return c
}

func signApp(t *testing.T, c jwt.MapClaims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString([]byte(testJWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func withScope(scope string) func(jwt.MapClaims) { return func(c jwt.MapClaims) { c["scope"] = scope } }

func without(claim string) func(jwt.MapClaims) { return func(c jwt.MapClaims) { delete(c, claim) } }

func withClaim(name string, value any) func(jwt.MapClaims) {
	return func(c jwt.MapClaims) { c[name] = value }
}

// proven sends token as the bearer with a proof under key for this exact call, and the body if any.
func proven(token, key, body string) func(*http.Request) {
	return func(req *http.Request) {
		if body != "" {
			req.Body = io.NopCloser(strings.NewReader(body))
			req.ContentLength = int64(len(body))
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set(mcpproof.Header, proofFor(req, key, token))
	}
}

// proofFor is a proof under key for req as it stands now: its method, target, tenant header, token and
// body. It reads the body and puts it back.
func proofFor(req *http.Request, key, token string) string {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	call := mcpproof.Call{Method: req.Method, Target: req.URL.RequestURI(), Tenant: req.Header.Get(modes.TenantHeader), Token: token, Body: body}
	return mcpproof.Sign(key, call, time.Now())
}

// bodyOf is a JSON object body, empty when it is not one.
func bodyOf(b []byte) map[string]any {
	out := map[string]any{}
	_ = json.Unmarshal(b, &out)
	return out
}

var errSessionStore = errors.New("session store down")

// newAppRigWith is newAppRig with more options.
func newAppRigWith(t *testing.T, manifest *proxy.RouteManifest, opts ...DepsOption) *appRig {
	t.Helper()
	a := &appRig{sessions: &fakeSessions{}, keys: &fakeKeys{}}
	all := append([]DepsOption{WithAppMCP(a.keys, appIssuer), WithSessionCheck(a.sessions.check)}, opts...)
	a.rig = newRigWith(t, "dev", manifest, all, withMCPKey)
	return a
}
