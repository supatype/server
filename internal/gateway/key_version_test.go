package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/mcpproof"
)

func withKeyVersion(v string) rigOption {
	return func(c *config.Config) {
		withMCPKey(c)
		c.TenantKeyVersion = v
	}
}

func keyVersionOf(h http.Header) string { return h.Get(mcpproof.KeyVersionHeader) }

const keyVersionProxyTarget = "/studio/proxy/rest/v1/posts?select=id"

// A proof that does not verify, on a call that carried one, is refused as before and the refusal says which
// key version this gateway holds.
func TestKeyVersionIsToldOnAProofRefusal(t *testing.T) {
	r := newRig(t, "dev", withKeyVersion("3"))
	rec := r.do(http.MethodGet, keyVersionProxyTarget, asMCP(mcpToken(t), "the-key-of-another-version"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
	if got := keyVersionOf(rec.Header()); got != "3" {
		t.Fatalf("key version header %q, want 3", got)
	}
}

func TestKeyVersionDefaultsToOneWhenUnset(t *testing.T) {
	r := newRig(t, "dev", withKeyVersion(""))
	rec := r.do(http.MethodGet, keyVersionProxyTarget, asMCP(mcpToken(t), "another-key"))
	if got := keyVersionOf(rec.Header()); got != "1" {
		t.Fatalf("key version header %q, want 1", got)
	}
}

// Only a call that carried a proof is told. A call with a bearer and no proof, a proven call, and a call
// outside the MCP's routes get no header.
func TestKeyVersionIsNotToldWithoutAProofOrOnSuccess(t *testing.T) {
	token := mcpToken(t)
	cases := map[string]struct {
		target string
		mutate func(*http.Request)
		status int
	}{
		"no proof header": {keyVersionProxyTarget, func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Supatype-Acting-Mode", "studio")
		}, http.StatusUnauthorized},
		"a valid proof": {keyVersionProxyTarget, asMCP(token, testMCPKey), http.StatusOK},
		"a proof on a route that is not the MCP's": {"/rest/v1/posts", asMCP(token, "another-key"), http.StatusUnauthorized},
	}
	for name, c := range cases {
		r := newRig(t, "dev", withKeyVersion("3"))
		rec := r.do(http.MethodGet, c.target, c.mutate)
		if rec.Code != c.status {
			t.Errorf("%s: status %d, want %d", name, rec.Code, c.status)
		}
		if got := keyVersionOf(rec.Header()); got != "" {
			t.Errorf("%s: key version header %q, want none", name, got)
		}
	}
}

// The app MCP's proof-only routes tell it too, and only when a proof was sent.
func TestKeyVersionIsToldOnTheAppMCPProofOnlyRoutes(t *testing.T) {
	for _, path := range []string{"/app-mcp/origins"} {
		a := &appRig{sessions: &fakeSessions{}, keys: &fakeKeys{}}
		a.rig = newRigWith(t, "dev", appManifest(),
			[]DepsOption{WithAppMCP(a.keys, appIssuer), WithSessionCheck(a.sessions.check)}, withKeyVersion("5"))
		bad := a.do(http.MethodGet, path, proven("", "another-key", ""))
		if bad.Code != http.StatusUnauthorized || keyVersionOf(bad.Header()) != "5" {
			t.Errorf("%s bad proof: status %d header %q, want 401 and 5", path, bad.Code, keyVersionOf(bad.Header()))
		}
		none := a.do(http.MethodGet, path, nil)
		if none.Code != http.StatusUnauthorized || keyVersionOf(none.Header()) != "" {
			t.Errorf("%s no proof: status %d header %q, want 401 and none", path, none.Code, keyVersionOf(none.Header()))
		}
		good := a.do(http.MethodGet, path, proven("", testMCPKey, ""))
		if good.Code != http.StatusOK || keyVersionOf(good.Header()) != "" {
			t.Errorf("%s good proof: status %d header %q", path, good.Code, keyVersionOf(good.Header()))
		}
	}
}

// A relayed call (the platform MCP) refused for its proof is told the version too, and only with a proof.
func TestKeyVersionIsToldOnARelayedProofRefusal(t *testing.T) {
	token := relayed(t)
	newRelayRig := func() *rig {
		return newRigWith(t, "dev", nil, []DepsOption{WithSessionCheck((&fakeSessions{}).check)}, withKeyVersion("4"))
	}
	bad := newRelayRig().do(http.MethodGet, relayedTarget, asRelayed(token, "another-key", ""))
	if bad.Code != http.StatusUnauthorized || keyVersionOf(bad.Header()) != "4" {
		t.Errorf("bad proof: status %d header %q, want 401 and 4", bad.Code, keyVersionOf(bad.Header()))
	}
	none := newRelayRig().do(http.MethodGet, relayedTarget, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Supatype-Acting-Mode", "studio")
	})
	if none.Code != http.StatusUnauthorized || keyVersionOf(none.Header()) != "" {
		t.Errorf("no proof: status %d header %q, want 401 and none", none.Code, keyVersionOf(none.Header()))
	}
}

// A gateway that somehow holds no valid version never advertises one below 1: the shared MCP derives
// the key from the number, and 0 or a negative one names no key.
func TestRefusedProofNeverAdvertisesBelowOne(t *testing.T) {
	for _, held := range []int{0, -4} {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set(mcpproof.Header, "a-proof")
		rec := httptest.NewRecorder()
		refusedProof(rec, req, held)
		if got := keyVersionOf(rec.Header()); got != "1" {
			t.Errorf("held %d: advertised %q, want 1", held, got)
		}
	}
}
