package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
)

// A call the control plane relays for a person carries the linked project user's token, which has no
// session of its own, marked as relayed, and a proof under the tenant's MCP gateway key. The gateway
// admits it on the MCP routes only (Phase-15.7 F1 (b)).

const relayedTarget = "/studio/proxy/rest/v1/posts?select=id"

// relayedToken is the control plane's linked-user token: the user audience, no session_id, and the
// relay marker. extra is spliced into the claims to vary one thing.
func relayedToken(t *testing.T, extra string) string {
	return signedClaims(t, `{"sub":"admin-user","role":"authenticated","aud":"authenticated",`+
		`"app_metadata":{"role":"admin"},"mcp_mode":"studio",`+extra+`"exp":`+itoa(int(time.Now().Add(time.Hour).Unix()))+`}`)
}

func relayed(t *testing.T) string { return relayedToken(t, `"`+mcpproof.RelayClaim+`":true,`) }

// asRelayed sends token as the bearer, acting as Studio, with a proof under key for tenant, which is
// also the tenant the call names.
func asRelayed(token, key, tenant string) func(*http.Request) {
	return func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Supatype-Acting-Mode", "studio")
		if tenant != "" {
			req.Header.Set(modes.TenantHeader, tenant)
		}
		req.Header.Set(mcpproof.Header, proofFor(req, key, token))
	}
}

func relayRig(t *testing.T) (*rig, *fakeSessions) {
	t.Helper()
	s := &fakeSessions{}
	return newRigWith(t, "dev", nil, []DepsOption{WithSessionCheck(s.check)}, withMCPKey), s
}

func TestARelayedCallWithTheProofIsAdmittedWithoutASession(t *testing.T) {
	r, sessions := relayRig(t)
	rec := r.do(http.MethodGet, relayedTarget, asRelayed(relayed(t), testMCPKey, ""))
	got, ok := r.lastHit()
	if rec.Code != http.StatusOK || !ok || got.upstream != "postgrest" {
		t.Fatalf("status %d (%s), reached %v", rec.Code, rec.Body.String(), ok)
	}
	if sessions.called() != 0 {
		t.Fatalf("session check ran %d times for a relayed call", sessions.called())
	}
}

func assertRefusedUnauthorised(t *testing.T, r *rig, name, target string, mutate func(*http.Request)) {
	t.Helper()
	rec := r.do(http.MethodGet, target, mutate)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("%s: status %d %s, want 401", name, rec.Code, rec.Body.String())
	}
	if got, ok := r.lastHit(); ok {
		t.Errorf("%s: reached %s", name, got.upstream)
	}
}

func TestARelayedCallWithoutTheTenantsProofIsRefused(t *testing.T) {
	token := relayed(t)
	refusals := map[string]func(*http.Request){
		"no proof": func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Supatype-Acting-Mode", "studio")
		},
		"a proof under another tenant's key": asRelayed(token, mcpproof.TenantKey(make([]byte, 32), "other"), ""),
		"a proof for another tenant": func(req *http.Request) {
			asRelayed(token, testMCPKey, "tenant-b")(req)
			req.Header.Set(modes.TenantHeader, "tenant-a")
		},
		"a proof for another token": func(req *http.Request) {
			asRelayed(relayedToken(t, `"`+mcpproof.RelayClaim+`":true,"jti":"x",`), testMCPKey, "")(req)
			req.Header.Set("Authorization", "Bearer "+token)
		},
	}
	for name, mutate := range refusals {
		r, _ := relayRig(t)
		assertRefusedUnauthorised(t, r, name, relayedTarget, mutate)
	}
}

func TestARelayedCallOffTheMCPRoutesIsRefused(t *testing.T) {
	token := relayed(t)
	targets := []string{
		"/studio/schema", "/studio/proxy/storage/v1/object/b/k", "/studio/proxy/rest/v1/../../auth/v1/user",
		"/studio/proxy/rest/v1/%2e%2e/%2e%2e/auth/v1/user", "/studio/proxy/rest/v1/a%2Fb", "/studio/proxy/rest/v1/./posts",
		"/studio/proxy/rest/v1/a%5Cb",
	}
	for _, target := range targets {
		r, _ := relayRig(t)
		assertRefusedUnauthorised(t, r, target, target, asRelayed(token, testMCPKey, ""))
	}
}

func TestTheSessionCheckStillAppliesToEveryNonRelayedToken(t *testing.T) {
	sessionless := relayedToken(t, "")
	withSession := relayedToken(t, `"session_id":"s1",`)
	marked := relayedToken(t, `"`+mcpproof.RelayClaim+`":false,"session_id":"s1",`)
	for name, token := range map[string]string{"no marker, no session": sessionless, "ended session": withSession, "marker false": marked} {
		r, sessions := relayRig(t)
		sessions.ended = map[string]bool{"s1": true}
		assertRefusedUnauthorised(t, r, name+" with a proof", relayedTarget, asRelayed(token, testMCPKey, ""))
		r, sessions = relayRig(t)
		sessions.ended = map[string]bool{"s1": true}
		assertRefusedUnauthorised(t, r, name+" without a proof", relayedTarget, func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Supatype-Acting-Mode", "studio")
		})
	}
}

func TestARelayedClaimAloneAdmitsNothing(t *testing.T) {
	r, _ := relayRig(t)
	assertRefusedUnauthorised(t, r, "marker on a public route's Studio call", "/studio/schema", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+relayed(t))
	})
}

const relayedPostTarget = "/studio/proxy/rest/v1/posts?id=eq.1"

// asRelayedWithBody is asRelayed for a call that carries body, signed over that body.
func asRelayedWithBody(token, key, signedBody, sentBody string) func(*http.Request) {
	return func(req *http.Request) {
		req.Body = io.NopCloser(strings.NewReader(signedBody))
		asRelayed(token, key, "")(req)
		req.Body = io.NopCloser(strings.NewReader(sentBody))
		req.ContentLength = int64(len(sentBody))
	}
}

func TestARelayedCallIsForwardedWithItsBodyIntact(t *testing.T) {
	r, _ := relayRig(t)
	body := `{"title":"x"}`
	// A GET that carries a body: admission does not depend on the method, and a write would need an audit table.
	rec := r.do(http.MethodGet, relayedPostTarget, asRelayedWithBody(relayed(t), testMCPKey, body, body))
	got, ok := r.lastHit()
	if rec.Code != http.StatusOK || !ok || got.body != body {
		t.Fatalf("status %d (%s), reached %v with body %q, want %q", rec.Code, rec.Body.String(), ok, got.body, body)
	}
}

func TestARelayedCallWithAnotherBodyThanTheProofCoversIsRefused(t *testing.T) {
	r, _ := relayRig(t)
	rec := r.do(http.MethodPatch, relayedPostTarget, asRelayedWithBody(relayed(t), testMCPKey, `{"title":"x"}`, `{"title":"evil"}`))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d %s, want 401", rec.Code, rec.Body.String())
	}
	if got, ok := r.lastHit(); ok {
		t.Fatalf("reached %s with body %q", got.upstream, got.body)
	}
}

func TestAReplayedRelayedProofIsRefused(t *testing.T) {
	r, _ := relayRig(t)
	token := relayed(t)
	var header string
	first := r.do(http.MethodGet, relayedTarget, func(req *http.Request) {
		asRelayed(token, testMCPKey, "")(req)
		header = req.Header.Get(mcpproof.Header)
	})
	if first.Code != http.StatusOK {
		t.Fatalf("first use: status %d %s", first.Code, first.Body.String())
	}
	hitsBefore := len(r.hits)
	again := r.do(http.MethodGet, relayedTarget, func(req *http.Request) {
		asRelayed(token, testMCPKey, "")(req)
		req.Header.Set(mcpproof.Header, header)
	})
	if again.Code != http.StatusUnauthorized || len(r.hits) != hitsBefore {
		t.Fatalf("the same proof again: status %d, upstream hits %d to %d, want 401 and no new hit", again.Code, hitsBefore, len(r.hits))
	}
}

// elevatedRelayed is the control plane's token for an elevated call made for a person with no linked
// project user: the sentinel role, the platform account as the subject, the relay marker, the elevated mode
// and the project role, no session.
func elevatedRelayed(t *testing.T, role string) string {
	return signedClaims(t, `{"sub":"platform-account-1","role":"`+mcpproof.ElevatedRelayRole+`","aud":"authenticated","`+mcpproof.RelayClaim+`":true,`+
		`"mcp_mode":"elevated","mcp_role":"`+role+`","exp":`+itoa(int(time.Now().Add(time.Minute).Unix()))+`}`)
}

// asRelayedIn is asRelayed for a call that asks for acting mode mode, with a v2 proof for that call.
func asRelayedIn(mode, token, key string) func(*http.Request) {
	return func(req *http.Request) {
		asRelayed(token, key, "")(req)
		req.Header.Set("X-Supatype-Acting-Mode", mode)
		req.Header.Set(mcpproof.Header, proofFor(req, key, token))
	}
}

func TestAnElevatedRelayedCallReachesTheDataAPIAsTheServiceRoleKeyNotItsOwnToken(t *testing.T) {
	r, _ := relayRig(t)
	token := elevatedRelayed(t, "admin")
	rec := r.do(http.MethodGet, relayedTarget, asRelayedIn("elevated", token, testMCPKey))
	got, ok := r.lastHit()
	if rec.Code != http.StatusOK || !ok || got.upstream != "postgrest" {
		t.Fatalf("status %d (%s), reached %v", rec.Code, rec.Body.String(), ok)
	}
	if auth := got.header.Get("Authorization"); auth != "Bearer service-role-key" || strings.Contains(auth, token) {
		t.Fatalf("upstream authorization %q, want the project's service role key and not the relayed token", auth)
	}
	if mode := rec.Header().Get("X-Supatype-Acting-Mode"); mode != "elevated" {
		t.Fatalf("answered mode %q, want elevated", mode)
	}
}

func TestARelayedCallIsRefusedWhenTheHeaderIsNotTheModeTheTokenWasMadeFor(t *testing.T) {
	cases := map[string]struct{ mode, token string }{
		"a studio token with the header switched to elevated":  {"elevated", relayed(t)},
		"an elevated token with the header switched to studio": {"studio", elevatedRelayed(t, "admin")},
		"a studio token with no mode claim at all":             {"studio", relayedToken(t, `"`+mcpproof.RelayClaim+`":true,"mcp_mode":"","jti":"x",`)},
	}
	for name, c := range cases {
		r, _ := relayRig(t)
		assertRefusedForbiddenOrUnauthorised(t, r, name, asRelayedIn(c.mode, c.token, testMCPKey))
	}
}

func TestARelayedCallWithALegacyV1ProofIsRefused(t *testing.T) {
	token := relayed(t)
	r, _ := relayRig(t)
	assertRefusedUnauthorised(t, r, "v1 proof", relayedTarget, func(req *http.Request) {
		asRelayed(token, testMCPKey, "")(req)
		unix := strconv.FormatInt(time.Now().Unix(), 10)
		sum := sha256.Sum256([]byte(token))
		mac := hmac.New(sha256.New, []byte(testMCPKey))
		mac.Write([]byte(strings.Join([]string{"supatype-mcp-proof-v1", req.Method, req.URL.RequestURI(), req.Header.Get(modes.TenantHeader), unix, hex.EncodeToString(sum[:])}, "\n")))
		req.Header.Set(mcpproof.Header, "t="+unix+",s="+hex.EncodeToString(mac.Sum(nil)))
	})
}

func TestTheRelayMarkerIsRefusedOnAnyRouteItWasNotAdmittedOn(t *testing.T) {
	elevated := elevatedRelayed(t, "admin")
	for name, tc := range map[string]struct {
		target string
		token  string
	}{
		"a data API call, as PostgREST would see the minted token": {"/rest/v1/posts", elevated},
		"the SQL runner": {"/studio/proxy/sql", elevated},
		"storage":        {"/storage/v1/object/b/k", elevated},
		"a linked user's relayed token on the public data API": {"/rest/v1/posts", relayed(t)},
		"an MCP route reached with the proof of another token": {relayedTarget, elevated},
	} {
		r, _ := relayRig(t)
		assertRefusedUnauthorised(t, r, name, tc.target, func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+tc.token)
			req.Header.Set("X-Supatype-Acting-Mode", "elevated")
			if tc.target == relayedTarget {
				req.Header.Set(mcpproof.Header, proofFor(req, testMCPKey, relayed(t)))
			}
		})
	}
	r, _ := relayRig(t)
	assertRefusedUnauthorised(t, r, "the marker in the apikey header", "/rest/v1/posts", func(req *http.Request) { req.Header.Set("apikey", elevated) })
}

func TestTheSentinelRoleIsNotTheServiceRole(t *testing.T) {
	if mcpproof.ElevatedRelayRole == "service_role" || mcpproof.ElevatedRelayRole == "authenticated" || mcpproof.ElevatedRelayRole == "anon" {
		t.Fatalf("the sentinel role %q is a role an upstream knows", mcpproof.ElevatedRelayRole)
	}
	r, _ := relayRig(t)
	// Without the marker the sentinel token is just a project token with a role nothing grants: it reaches the
	// data API as that role, which PostgREST has no grants for, and is no service key.
	token := signedClaims(t, `{"sub":"x","role":"`+mcpproof.ElevatedRelayRole+`","aud":"authenticated","exp":`+itoa(int(time.Now().Add(time.Minute).Unix()))+`}`)
	rec := r.do(http.MethodGet, relayedTarget, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Supatype-Acting-Mode", "elevated")
	})
	if got, ok := r.lastHit(); ok && got.header.Get("Authorization") == "Bearer service-role-key" {
		t.Fatalf("an unmarked sentinel token was elevated (status %d)", rec.Code)
	}
}

func TestARelayedCallThatIsNotElevatedOrThatLacksTheProofOrIsOffTheMCPRoutesIsRefused(t *testing.T) {
	token := elevatedRelayed(t, "admin")
	for _, mode := range []string{"studio", "self", "anon"} {
		r, _ := relayRig(t)
		assertRefusedForbiddenOrUnauthorised(t, r, mode, asRelayedIn(mode, token, testMCPKey))
	}
	r, _ := relayRig(t)
	assertRefusedForbiddenOrUnauthorised(t, r, "no proof", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Supatype-Acting-Mode", "elevated")
	})
	r, _ = relayRig(t)
	assertRefusedForbiddenOrUnauthorised(t, r, "another tenant's key", asRelayedIn("elevated", token, mcpproof.TenantKey(make([]byte, 32), "other")))
	r, _ = relayRig(t)
	rec := r.do(http.MethodGet, "/studio/schema", asRelayedIn("elevated", token, testMCPKey))
	if got, ok := r.lastHit(); rec.Code < 400 || ok {
		t.Fatalf("a route that is not an MCP route: status %d, reached %s", rec.Code, got.upstream)
	}
}

// assertRefusedForbiddenOrUnauthorised checks the call was refused with a 401 or 403 and reached no upstream.
func assertRefusedForbiddenOrUnauthorised(t *testing.T, r *rig, name string, mutate func(*http.Request)) {
	t.Helper()
	rec := r.do(http.MethodGet, relayedTarget, mutate)
	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Errorf("%s: status %d %s, want 401 or 403", name, rec.Code, rec.Body.String())
	}
	if got, ok := r.lastHit(); ok {
		t.Errorf("%s: reached %s", name, got.upstream)
	}
}
