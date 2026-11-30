package gateway

import (
	"net/http"
	"reflect"
	"sort"
	"testing"
)

func getOrigins(a *appRig, mutate ...func(*http.Request)) (int, map[string]any) {
	rec := a.do(http.MethodGet, "/app-mcp/origins", func(req *http.Request) {
		proven("", testMCPKey, "")(req)
		for _, m := range mutate {
			m(req)
		}
	})
	return rec.Code, bodyOf(rec.Body.Bytes())
}

func originsOf(body map[string]any) []string {
	var out []string
	if list, ok := body["origins"].([]any); ok {
		for _, o := range list {
			out = append(out, o.(string))
		}
	}
	sort.Strings(out)
	return out
}

// The origins route lists the origins of the project's allowed app resources, normalised, and
// nothing else: not the Studio resources, not the issuer.
func TestOriginsRouteListsTheAppResourceOrigins(t *testing.T) {
	a := newAppRigWith(t, appManifest(), WithAppMCPHosts([]string{
		customOrigin + "/mcp", customOrigin + "/mcp/v1", "HTTPS://Other.Example:443/mcp/v1/", "https://studio-only.example/mcp",
	}))
	code, body := getOrigins(a)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	want := []string{customOrigin, "https://other.example"}
	sort.Strings(want)
	if got := originsOf(body); !reflect.DeepEqual(got, want) {
		t.Fatalf("origins %v, want %v", got, want)
	}
}

func TestOriginsRouteWithNoHostsListsNone(t *testing.T) {
	code, body := getOrigins(newAppRig(t, appManifest()))
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if list, ok := body["origins"].([]any); !ok || len(list) != 0 {
		t.Fatalf("origins %v, want an empty list", body["origins"])
	}
}

func TestOriginsRouteRefusesACallWithoutTheProof(t *testing.T) {
	a := newAppRigWith(t, appManifest(), WithAppMCPHosts([]string{customOrigin + "/mcp/v1"}))
	rec := a.do(http.MethodGet, "/app-mcp/origins", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
	rec = a.do(http.MethodGet, "/app-mcp/origins", func(req *http.Request) { proven("", "wrong-key-wrong-key-wrong-key-0000", "")(req) })
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key: status %d, want 401", rec.Code)
	}
}
