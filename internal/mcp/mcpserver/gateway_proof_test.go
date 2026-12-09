package mcpserver

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
)

// proofServer records what the gateway would check: the proof header and the call it covers, read
// the way the gateway reads it (audience_guard.go).
func proofServer(t *testing.T) (*httptest.Server, *[]mcpproof.Call, *[]string) {
	t.Helper()
	var calls []mcpproof.Call
	var proofs []string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("Authorization")
		if len(token) > 7 {
			token = token[7:]
		}
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, mcpproof.Call{Method: r.Method, Target: r.URL.RequestURI(), Tenant: r.Header.Get(modes.TenantHeader), Token: token, Body: body})
		proofs = append(proofs, r.Header.Get(mcpproof.Header))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &proofs
}

// Every call the MCP makes carries a proof the gateway accepts for exactly that call: method,
// target with its query, tenant and token.
func TestEveryGatewayCallCarriesAProof(t *testing.T) {
	srv, calls, proofs := proofServer(t)
	up := HTTPUpstream{Keys: FixedGatewayKey("self-host-key")}
	paths := []string{verifyPath, modelsPath, studioProxyRest + "posts?select=a%2Cb&id=eq.1", previewPath}
	for _, p := range paths {
		if _, err := up.Do(context.Background(), UpstreamRequest{Gateway: srv.URL, Token: "tok", Method: http.MethodPost, Path: p}); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range *calls {
		if !mcpproof.Verify("self-host-key", (*proofs)[i], c, time.Now()) {
			t.Errorf("%s %s: proof %q does not verify", c.Method, c.Target, (*proofs)[i])
		}
	}
}

// On Cloud each tenant's proof is made with that tenant's own derived key.
func TestCloudProofsUseTheTenantsDerivedKey(t *testing.T) {
	srv, calls, proofs := proofServer(t)
	master := make([]byte, 32)
	up := HTTPUpstream{Keys: DerivedGatewayKeys{Master: master}}
	_, err := up.Do(context.Background(), UpstreamRequest{
		Gateway: srv.URL, Token: "tok", TenantHeaders: kongHeaders(testTenant), Method: http.MethodGet, Path: verifyPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := (*calls)[0]
	if !mcpproof.Verify(mcpproof.TenantKey(master, string(testTenant)), (*proofs)[0], c, time.Now()) {
		t.Fatal("the proof does not verify under the tenant's key")
	}
	if mcpproof.Verify(mcpproof.TenantKey(master, string(otherTenant)), (*proofs)[0], c, time.Now()) {
		t.Fatal("the proof verifies under another tenant's key")
	}
}

func TestNoProofWithoutAKeyOrAToken(t *testing.T) {
	srv, _, proofs := proofServer(t)
	_, _ = HTTPUpstream{}.Do(context.Background(), UpstreamRequest{Gateway: srv.URL, Token: "tok", Method: http.MethodGet, Path: "/x"})
	_, _ = HTTPUpstream{Keys: FixedGatewayKey("k")}.Do(context.Background(), UpstreamRequest{Gateway: srv.URL, Method: http.MethodGet, Path: "/x"})
	for _, p := range *proofs {
		if p != "" {
			t.Fatalf("proof %q sent", p)
		}
	}
}

// The proof covers the bytes that go on the wire as the body.
func TestAGatewayCallProofCoversItsBody(t *testing.T) {
	srv, calls, proofs := proofServer(t)
	up := HTTPUpstream{Keys: FixedGatewayKey("self-host-key")}
	body := []byte(`{"title":"x"}`)
	req := UpstreamRequest{Gateway: srv.URL, Token: "tok", Method: http.MethodPost, Path: previewPath, Body: body}
	if _, err := up.Do(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	c := (*calls)[0]
	if string(c.Body) != string(body) || !mcpproof.Verify("self-host-key", (*proofs)[0], c, time.Now()) {
		t.Fatalf("the proof does not verify for the body that was sent (%q)", c.Body)
	}
	c.Body = []byte(`{"title":"y"}`)
	if mcpproof.Verify("self-host-key", (*proofs)[0], c, time.Now()) {
		t.Fatal("the proof verifies for another body")
	}
}
