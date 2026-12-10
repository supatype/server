package platformmcp

import (
	"context"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

const opaqueSample = "spt_0123456789abcdef0123456789abcdef01234567"

func TestOpaqueTokenIsForwardedToTheControlPlane(t *testing.T) {
	r := newRig(t, 0)
	r.cp.mu.Lock()
	r.cp.subject = "user-opaque"
	r.cp.mu.Unlock()
	cs := r.connect(t, opaqueSample)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) == 0 {
		t.Fatalf("listing tools for an opaque token: %v, %d tools", err, len(tools.Tools))
	}
	structured(t, callTool(t, cs, "list_organizations", nil))
	if got := r.cp.only(t); got.auth != "Bearer "+opaqueSample || got.proof == "" {
		t.Errorf("control plane saw auth %q proof %q", got.auth, got.proof)
	}
	if e := r.audit.all(); len(e) != 1 || e[0].Sub != "user-opaque" || e[0].Result != mcpserver.ResultOK {
		t.Errorf("audit %+v", e)
	}
}

func TestOpaqueTokenWithoutVerifiedSubjectIsNotTrusted(t *testing.T) {
	r := newRig(t, 0)
	r.cp.mu.Lock()
	r.cp.noSubject = true
	r.cp.mu.Unlock()
	if res := callTool(t, r.connect(t, opaqueSample), "list_organizations", nil); !res.IsError {
		t.Errorf("an opaque token answered with no verified subject must not be trusted")
	}
}

func TestMalformedOpaqueTokensAreRefused(t *testing.T) {
	cases := map[string]string{
		"too short":     "spt_0123456789abcdef",
		"too long":      opaqueSample + "0",
		"uppercase hex": "spt_0123456789ABCDEF0123456789abcdef01234567",
		"non hex":       "spt_0123456789abcdef0123456789abcdef0123456z",
		"wrong prefix":  "spx_0123456789abcdef0123456789abcdef01234567",
		"bare prefix":   "spt_",
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, 0)
			resp := r.post(t, authHeader(token), listOrgsCall)
			got := resp.Header.Get("WWW-Authenticate")
			if resp.StatusCode != 401 || !strings.Contains(got, `scope="mcp:read mcp:write mcp:deploy"`) {
				t.Errorf("status %d challenge %q, want 401 with the platform scopes", resp.StatusCode, got)
			}
			if n := len(r.cp.requests()); n != 0 {
				t.Errorf("%d control plane calls, want none", n)
			}
		})
	}
}

func TestInFlightCapIsPerTokenNotPerClaimedSubject(t *testing.T) {
	r := newRig(t, 1)
	gate := make(chan struct{})
	r.cp.mu.Lock()
	r.cp.gate = gate
	r.cp.mu.Unlock()
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(gate) }) })
	victim := r.connect(t, mint(t, claims()))
	forged := r.connect(t, mint(t, with(claims(), "jti", "forged")))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = victim.CallTool(context.Background(), &sdk.CallToolParams{Name: "list_organizations"})
	}()
	waitForRequests(t, r.cp, 1)
	// The forged token names the victim's sub but is a different token: it has its own slot.
	go func() { _, _ = forged.CallTool(context.Background(), &sdk.CallToolParams{Name: "list_organizations"}) }()
	waitForRequests(t, r.cp, 2)
	if busy := callTool(t, victim, "list_organizations", nil); !busy.IsError || !strings.Contains(textOf(busy), "too many tool calls in flight") {
		t.Errorf("the same token twice must hit its cap: %q", textOf(busy))
	}
	once.Do(func() { close(gate) })
	<-done
}

func TestTokenKeyIsAHashOfTheRawToken(t *testing.T) {
	a, b := tokenKey("one"), tokenKey("two")
	if a == b || len(a) != 64 || strings.Contains(a, "one") {
		t.Errorf("keys %q %q", a, b)
	}
	if a != tokenKey("one") {
		t.Errorf("key is not stable")
	}
}
