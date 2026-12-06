package appmcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
)

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

const wantChallenge = `Bearer resource_metadata="` + testOrigin + `/.well-known/oauth-protected-resource/mcp/v1", scope="mcp:read mcp:write"`

func rawPost(t *testing.T, url, authorization string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(initializeBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestMetadataNamesTheAppResourceTheIssuerAndTheScopes(t *testing.T) {
	r := newRig(t, nil)
	resp, err := http.Get(r.srv.URL + "/.well-known/oauth-protected-resource/mcp/v1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var doc struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ScopesSupported      []string `json:"scopes_supported"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || doc.Resource != testOrigin+"/mcp/v1" {
		t.Fatalf("status %d resource %q", resp.StatusCode, doc.Resource)
	}
	if len(doc.AuthorizationServers) != 1 || doc.AuthorizationServers[0] != testOrigin+"/auth/v1" {
		t.Errorf("authorization_servers = %v", doc.AuthorizationServers)
	}
	if strings.Join(doc.ScopesSupported, " ") != "mcp:read mcp:write" {
		t.Errorf("scopes_supported = %v", doc.ScopesSupported)
	}
	// Public and tokenless: the only call it may make is the cached, proven read of the app's name.
	if n := r.gw.total() - len(r.gw.seen("/app-mcp/origins")); n != 0 {
		t.Errorf("metadata is public and may only read /app-mcp/origins, made %d other calls", n)
	}
}

func TestNoTokenGets401WithTheAppChallenge(t *testing.T) {
	r := newRig(t, nil)
	for name, header := range map[string]string{"no header": "", "garbage": "Bearer not-a-jwt", "basic": "Basic dTpw"} {
		resp := rawPost(t, r.srv.URL+"/mcp/v1", header)
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != wantChallenge {
			t.Errorf("%s: status %d challenge %q, want 401 and %q", name, resp.StatusCode, resp.Header.Get("WWW-Authenticate"), wantChallenge)
		}
	}
	if n := r.gw.total(); n != 0 {
		t.Errorf("a request with no usable token must not reach the gateway, made %d calls", n)
	}
}

func TestATokenForAnotherResourceIsRefusedBeforeAnyGatewayCall(t *testing.T) {
	r := newRig(t, nil)
	cases := map[string]func(jwt.MapClaims){
		"studio resource": func(c jwt.MapClaims) { c["aud"] = []string{testOrigin + "/mcp"} },
		"api audience":    func(c jwt.MapClaims) { c["aud"] = "authenticated" },
		"no audience":     func(c jwt.MapClaims) { delete(c, "aud") },
		"wrong issuer":    func(c jwt.MapClaims) { c["iss"] = "https://other.example.test/auth/v1" },
		"expired":         func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() },
		"no expiry":       func(c jwt.MapClaims) { delete(c, "exp") },
		"no subject":      func(c jwt.MapClaims) { c["sub"] = " " },
	}
	for name, mutate := range cases {
		resp := rawPost(t, r.srv.URL+"/mcp/v1", "Bearer "+token(t, "u1", mutate))
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != wantChallenge {
			t.Errorf("%s: status %d challenge %q", name, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
	if n := r.gw.total(); n != 0 {
		t.Errorf("refused on the claims, so no gateway call: made %d", n)
	}
}

func TestAGoodTokenIsVerifiedByTheGatewayWithTheProof(t *testing.T) {
	r := newRig(t, nil)
	tok := token(t, "u1", nil)
	r.connect(t, tok)
	got := r.gw.seen("/app-mcp/auth/verify")
	if len(got) == 0 || got[0].Auth != tok || !got[0].Proved || got[0].Method != http.MethodGet {
		t.Fatalf("verify calls = %+v, want a proved GET with the caller's own token", got)
	}
}

func TestAGatewayRefusalIs401AndAnUnreachableOneIs503(t *testing.T) {
	r := newRig(t, nil)
	r.gw.verifyStatus = http.StatusUnauthorized
	resp := rawPost(t, r.srv.URL+"/mcp/v1", "Bearer "+token(t, "u1", nil))
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != wantChallenge {
		t.Errorf("refused token: status %d challenge %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	r.gw.verifyStatus = http.StatusInternalServerError
	resp = rawPost(t, r.srv.URL+"/mcp/v1", "Bearer "+token(t, "u2", nil))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("gateway error: status %d, want 503", resp.StatusCode)
	}
}

func TestAVerifiedAnswerIsReusedForTheSameTokenAndNotAcrossTokens(t *testing.T) {
	r := newRig(t, nil)
	tok := token(t, "u1", nil)
	for range 3 {
		rawPost(t, r.srv.URL+"/mcp/v1", "Bearer "+tok)
	}
	if n := len(r.gw.seen("/app-mcp/auth/verify")); n != 1 {
		t.Fatalf("verify calls for one token = %d, want 1 (cached)", n)
	}
	rawPost(t, r.srv.URL+"/mcp/v1", "Bearer "+token(t, "u2", nil))
	if n := len(r.gw.seen("/app-mcp/auth/verify")); n != 2 {
		t.Fatalf("verify calls after a second token = %d, want 2", n)
	}
}

func TestAnAPIKeyIsExchangedAtTheGatewayThenUsedAsAToken(t *testing.T) {
	r := newRig(t, nil)
	r.gw.keyToken = token(t, "u1", func(c jwt.MapClaims) { c["client_id"] = "api-key:k1"; delete(c, "session_id") })
	cs := r.connect(t, goodAPIKey)
	toolNames(t, cs)

	ex := r.gw.seen("/app-mcp/auth/key")
	if len(ex) == 0 || ex[0].Method != http.MethodPost || !ex[0].Proved || ex[0].Auth != "" {
		t.Fatalf("exchange calls = %+v, want a proved POST with no bearer", ex)
	}
	if !strings.Contains(ex[0].Body, goodAPIKey) {
		t.Errorf("exchange body %q does not carry the key", ex[0].Body)
	}
	if len(ex) != 1 {
		t.Errorf("the exchange is cached across the session's requests: %d calls", len(ex))
	}
	if v := r.gw.seen("/app-mcp/auth/verify"); len(v) == 0 || v[0].Auth != r.gw.keyToken {
		t.Errorf("verify must carry the exchanged token and never the raw key: %+v", v)
	}
	for _, req := range r.gw.seen("/") {
		if strings.Contains(req.Auth, "stmcp_") {
			t.Fatalf("the raw key went to %s as a bearer", req.URI)
		}
	}
}

func TestARevokedOrMalformedAPIKeyIs401(t *testing.T) {
	r := newRig(t, nil)
	r.gw.keyStatus = http.StatusUnauthorized
	resp := rawPost(t, r.srv.URL+"/mcp/v1", "Bearer "+goodAPIKey)
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != wantChallenge {
		t.Errorf("revoked: status %d challenge %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	before := len(r.gw.seen("/app-mcp/auth/key"))
	resp = rawPost(t, r.srv.URL+"/mcp/v1", "Bearer stmcp_short")
	if resp.StatusCode != http.StatusUnauthorized || len(r.gw.seen("/app-mcp/auth/key")) != before {
		t.Errorf("a malformed key is refused with no gateway call: status %d", resp.StatusCode)
	}
}

func TestWhenTheAppMCPIsOffInitializeSaysSoAndThereAreNoTools(t *testing.T) {
	r := newRig(t, nil)
	r.gw.verifyStatus = http.StatusNotFound
	r.gw.verifyBody = `{"error":"app_mcp_off"}`
	cs := r.connect(t, token(t, "u1", nil))

	init := cs.InitializeResult()
	if !strings.Contains(init.Instructions, "app_mcp_off") || !strings.Contains(strings.ToLower(init.Instructions), "off") {
		t.Errorf("instructions = %q, want a clear message naming app_mcp_off", init.Instructions)
	}
	if tools := toolNames(t, cs); len(tools) != 0 {
		t.Errorf("tools = %v, want none", tools)
	}
	if n := len(r.gw.seen("/rest/")); n != 0 {
		t.Errorf("data calls = %d, want none", n)
	}
}

func TestAStudioTokenCannotConnectToTheAppMCP(t *testing.T) {
	r := newRig(t, nil)
	studio := token(t, "u1", func(c jwt.MapClaims) { c["aud"] = []string{testOrigin + "/mcp"} })
	if _, err := r.connectErr(studio); err == nil {
		t.Fatal("a Studio MCP token connected to the app MCP")
	}
}

func TestAGatewayThatVerifiedADifferentSubjectIsNotTrusted(t *testing.T) {
	r := newRig(t, nil)
	r.gw.verifyBody = `{"sub":"someone-else","email":"e","client_id":"c","scopes":["mcp:read"]}`
	resp := rawPost(t, r.srv.URL+"/mcp/v1", "Bearer "+token(t, "u1", nil))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401: the answer is for another user than the token names", resp.StatusCode)
	}
}

func TestTheKeyExchangeNamesTheAppResource(t *testing.T) {
	r := newRig(t, nil)
	r.gw.keyToken = token(t, "u1", nil)
	r.connect(t, goodAPIKey)
	body := r.gw.seen("/app-mcp/auth/key")[0].Body
	var got struct{ Key, Resource string }
	if err := json.Unmarshal([]byte(body), &got); err != nil || got.Resource != testOrigin+"/mcp/v1" || got.Key != goodAPIKey {
		t.Fatalf("exchange body = %s (%v), want key and resource %s", body, err, testOrigin+"/mcp/v1")
	}
}
