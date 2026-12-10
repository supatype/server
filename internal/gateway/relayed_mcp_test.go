package gateway

import (
	"io"
	"net/http"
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
		`"app_metadata":{"role":"admin"},`+extra+`"exp":`+itoa(int(time.Now().Add(time.Hour).Unix()))+`}`)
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
