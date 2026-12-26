package platformmcp

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

func authHeader(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

func TestMetadataNamesThePlatformScopesAndIssuer(t *testing.T) {
	r := newRig(t, 0)
	for _, path := range []string{mcpserver.MetadataPath, mcpserver.MetadataPath + "/mcp"} {
		resp, err := http.Get(r.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Resource string   `json:"resource"`
			Servers  []string `json:"authorization_servers"`
			Scopes   []string `json:"scopes_supported"`
			Methods  []string `json:"bearer_methods_supported"`
			Name     string   `json:"resource_name"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&doc)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || doc.Resource != testResource || len(doc.Servers) != 1 || doc.Servers[0] != testIssuer {
			t.Errorf("%s: status %d doc %+v", path, resp.StatusCode, doc)
		}
		if strings.Join(doc.Scopes, " ") != "mcp:read mcp:write mcp:deploy" || doc.Methods[0] != "header" || doc.Name != "Supatype" {
			t.Errorf("%s: scopes %v methods %v name %q", path, doc.Scopes, doc.Methods, doc.Name)
		}
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("metadata made %d control plane calls, want none", n)
	}
}

func TestUnauthenticatedChallengeNamesMetadataAndScopes(t *testing.T) {
	r := newRig(t, 0)
	resp := r.post(t, nil, listOrgsCall)
	got := resp.Header.Get("WWW-Authenticate")
	want := `resource_metadata="https://mcp.example.test/.well-known/oauth-protected-resource/mcp"`
	if resp.StatusCode != 401 || !strings.Contains(got, want) || !strings.Contains(got, `scope="mcp:read mcp:write mcp:deploy"`) {
		t.Errorf("status %d challenge %q", resp.StatusCode, got)
	}
}

func TestPrecheckRefusesBeforeAnyUpstreamCall(t *testing.T) {
	good := claims()
	cases := map[string]string{
		"wrong audience":  mint(t, with(good, "aud", []string{"https://other.example.test/mcp"})),
		"wrong issuer":    mint(t, with(good, "iss", "https://evil.example.test/auth/v1")),
		"expired":         mint(t, with(good, "exp", time.Now().Add(-time.Hour).Unix())),
		"no subject":      mint(t, with(good, "sub", nil)),
		"no expiry":       mint(t, with(good, "exp", nil)),
		"no mcp scope":    mint(t, with(good, "scope", "openid org:o1")),
		"no scope at all": mint(t, with(good, "scope", nil)),
		"not a jwt":       "garbage",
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

func TestAudienceAmongSeveralIsAccepted(t *testing.T) {
	r := newRig(t, 0)
	token := mint(t, with(claims(), "aud", []string{"https://other.example.test", testResource}))
	cs := r.connect(t, token)
	structured(t, callTool(t, cs, "list_organizations", nil))
}

func TestWriteScopeAloneIsEnough(t *testing.T) {
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, with(claims(), "scope", "mcp:write org:o1")))
	structured(t, callTool(t, cs, "list_organizations", nil))
}

func TestCookieAloneIsRefusedAndNeverForwarded(t *testing.T) {
	r := newRig(t, 0)
	resp := r.post(t, http.Header{"Cookie": {"sb-session=" + mint(t, claims())}}, listOrgsCall)
	if resp.StatusCode != 401 {
		t.Errorf("status %d, want 401", resp.StatusCode)
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want none", n)
	}
}

func TestCookieAlongsideBearerIsNotForwarded(t *testing.T) {
	r := newRig(t, 0)
	h := authHeader(mint(t, claims()))
	h.Set("Cookie", "sb-session=other")
	resp := r.post(t, h, listOrgsCall)
	_, _ = io.Copy(io.Discard, resp.Body)
	if got := r.cp.only(t); got.cookie != "" {
		t.Errorf("cookie %q reached the control plane", got.cookie)
	}
}

func TestOnlyThePlatformMCPIsMounted(t *testing.T) {
	r := newRig(t, 0)
	for _, path := range []string{"/mcp/v1", "/", "/mcp/v1/anything", mcpserver.MetadataPath + "/mcp/v1"} {
		resp, err := http.Get(r.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 404 {
			t.Errorf("%s status %d, want 404", path, resp.StatusCode)
		}
	}
	resp, _ := http.Get(r.srv.URL + "/health")
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("/health status %d", resp.StatusCode)
	}
}

func TestExpiryUsesTheExistingLeeway(t *testing.T) {
	r := newRig(t, 0)
	var c jwt.MapClaims = with(claims(), "exp", time.Now().Add(-10*time.Second).Unix())
	structured(t, callTool(t, r.connect(t, mint(t, c)), "list_organizations", nil))
}

// The platform MCP is stateless and its tools never change, so a subscriptions/listen request has
// nothing to stay open for. It must acknowledge and finish instead of holding the POST open forever.
func TestSubscriptionsListenReturnsAtOnceBecauseThereAreNoListChangesToStream(t *testing.T) {
	r := newRig(t, 0)
	req, err := http.NewRequest(http.MethodPost, r.srv.URL+mcpserver.MCPPath,
		strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+mint(t, claims()))
	req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("subscriptions/listen did not complete: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
	results := 0
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var msg map[string]json.RawMessage
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &msg) == nil && string(msg["id"]) == "7" {
			results++
		}
	}
	if results != 1 {
		t.Fatalf("got %d listen results in %q, want 1", results, body)
	}
}
