package gateway

import (
	"net/http"
	"testing"
)

const (
	foreignResource = "https://evil.example/mcp/v1"
	customOrigin    = "https://api.acme.example"
)

// An app audience on a host that is not the project's is admitted on no route: not the verify and
// models routes, and not the data API.
func TestAnAppAudienceOnAForeignHostIsRefused(t *testing.T) {
	token := signApp(t, appClaims(withClaim("aud", []string{foreignResource})))
	for _, target := range []string{"/app-mcp/auth/verify", "/app-mcp/models", "/rest/v1/task?select=id"} {
		a := newAppRig(t, appManifest())
		assertAudienceRefused(t, a.rig, target, http.MethodGet, target, proven(token, testMCPKey, ""))
	}
}

func TestAnAppAudienceOnAListedCustomDomainIsAdmitted(t *testing.T) {
	token := signApp(t, appClaims(withClaim("aud", []string{customOrigin + "/mcp/v1"})))
	a := newAppRigWith(t, appManifest(), WithAppMCPHosts([]string{customOrigin + "/mcp", customOrigin + "/mcp/v1"}))
	rec := a.do(http.MethodGet, "/app-mcp/auth/verify", proven(token, testMCPKey, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	b := newAppRig(t, appManifest())
	assertAudienceRefused(t, b.rig, "unlisted", http.MethodGet, "/app-mcp/auth/verify", proven(token, testMCPKey, ""))
}

func TestAKeyIsNotExchangedForAnAudienceOnAForeignHost(t *testing.T) {
	a := newAppRig(t, appManifest())
	withStoredKey(a, "mcp:read")
	code, _ := postKey(a, `{"key":"`+testAPIKey+`","resource":"`+foreignResource+`"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 invalid_resource", code)
	}
	if len(a.keys.used) != 0 {
		t.Error("the key was used for a refused resource")
	}
	code, _ = postKey(a, `{"key":"`+testAPIKey+`","resource":"HTTPS://Proj-Abc.example:443/mcp/v1/"}`)
	if code != http.StatusOK {
		t.Fatalf("a normalised spelling of the project's own resource: status %d", code)
	}
}
