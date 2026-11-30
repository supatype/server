package gateway

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/proxy"
)

// The stored switch is read on every call, so turning an operation off takes effect on the next
// request with no restart, for the gateway's exposure check and for what /app-mcp/models serves.
func TestTheStoredSwitchTakesEffectWithoutARestart(t *testing.T) {
	store := apiconfig.NewFileMCPSwitchStore(filepath.Join(t.TempDir(), "switch.json"))
	a := newAppRigWith(t, appManifest(), WithMCPSwitch(store))
	create := restCall{method: http.MethodPost, target: "/rest/v1/task", body: `{"title":"x"}`}

	if code, _, body := create.send(t, a, create.token(t)); code != http.StatusOK {
		t.Fatalf("before the switch: status %d %v, want 200", code, body)
	}

	if err := store.Set(context.Background(), testTenant, apiconfig.MCPSwitch{"Task": {Operations: []string{"create"}}}); err != nil {
		t.Fatal(err)
	}
	if code, _, body := create.send(t, a, create.token(t)); code != http.StatusForbidden || body["error"] != "not_exposed" {
		t.Errorf("after the switch: status %d %v, want 403 not_exposed", code, body)
	}
	read := restCall{method: http.MethodGet, target: "/rest/v1/task?select=id"}
	if code, _, body := read.send(t, a, read.token(t)); code != http.StatusOK {
		t.Errorf("an operation not switched off was refused: %d %v", code, body)
	}

	rec := a.do(http.MethodGet, "/app-mcp/models", proven(signApp(t, appClaims()), testMCPKey, ""))
	for _, op := range bodyModelOps(t, rec.Body.Bytes(), "Task") {
		if op == "create" {
			t.Errorf("/app-mcp/models still lists create: %s", rec.Body.String())
		}
	}

	if err := store.Set(context.Background(), testTenant, nil); err != nil {
		t.Fatal(err)
	}
	if code, _, body := create.send(t, a, create.token(t)); code != http.StatusOK {
		t.Errorf("after clearing the switch: status %d %v, want 200", code, body)
	}
}

// The switch is per tenant: one server answers many under header tenancy.
func TestTheStoredSwitchOfAnotherTenantDoesNotApply(t *testing.T) {
	store := apiconfig.NewFileMCPSwitchStore(filepath.Join(t.TempDir(), "switch.json"))
	if err := store.Set(context.Background(), "someone-else", apiconfig.MCPSwitch{"*": {All: true}}); err != nil {
		t.Fatal(err)
	}
	a := newAppRigWith(t, appManifest(), WithMCPSwitch(store))
	read := restCall{method: http.MethodGet, target: "/rest/v1/task?select=id"}
	if code, _, body := read.send(t, a, read.token(t)); code != http.StatusOK {
		t.Errorf("status %d %v, want 200", code, body)
	}
}

// A push replaces the manifest's section; the stored switch is laid over the new one.
func TestTheStoredSwitchSurvivesAManifestReload(t *testing.T) {
	store := apiconfig.NewFileMCPSwitchStore(filepath.Join(t.TempDir(), "switch.json"))
	if err := store.Set(context.Background(), "local", apiconfig.MCPSwitch{"Task": {Operations: []string{"delete"}}}); err != nil {
		t.Fatal(err)
	}
	manifest := appManifest()
	a := &appMCP{
		manifestFor: func(*http.Request) *proxy.RouteManifest { return manifest },
		switches:    store,
		tenantOf:    func(*http.Request) string { return "local" },
	}
	r, _ := http.NewRequest(http.MethodGet, "/", nil)

	app, _ := a.app(r)
	if !app.Disabled("Task", "delete") {
		t.Fatal("the switch was not applied")
	}
	manifest = appManifest() // what a push installs
	app, _ = a.app(r)
	if !app.Disabled("Task", "delete") || app.Disabled("Task", "read") {
		t.Errorf("after the reload disabled = %v, want delete only", app.DisabledOperations)
	}
}

// bodyModelOps is the operations /app-mcp/models lists for one model.
func bodyModelOps(t *testing.T, raw []byte, model string) []string {
	t.Helper()
	models, _ := bodyOf(raw)["models"].([]any)
	for _, m := range models {
		entry, _ := m.(map[string]any)
		if entry["model"] != model {
			continue
		}
		var ops []string
		for _, op := range entry["operations"].([]any) {
			ops = append(ops, op.(string))
		}
		return ops
	}
	return nil
}
