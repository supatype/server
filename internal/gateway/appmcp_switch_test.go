package gateway

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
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

type failingSwitchStore struct{}

func (failingSwitchStore) Get(context.Context, string) (apiconfig.MCPSwitch, error) {
	return nil, errors.New("keyspace down")
}
func (failingSwitchStore) Set(context.Context, string, apiconfig.MCPSwitch) error {
	return errors.New("keyspace down")
}

// A switch that cannot be read serves nothing rather than what an operator may have narrowed.
func TestAnUnreadableSwitchTurnsEveryOperationOff(t *testing.T) {
	a := &appMCP{
		manifestFor: func(*http.Request) *proxy.RouteManifest { return appManifest() },
		switches:    failingSwitchStore{},
		tenantOf:    func(*http.Request) string { return "local" },
	}
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	app, ok := a.app(r)
	if !ok || app == nil {
		t.Fatalf("app = %v, %v, want the section with everything off", app, ok)
	}
	if got := app.Served(); len(got) != 0 {
		t.Errorf("served %d models with the switch unreadable, want none", len(got))
	}
}

// blinkingSwitchStore is a store that stops answering once down is set.
type blinkingSwitchStore struct {
	apiconfig.MCPSwitchStore
	down bool
}

func (s *blinkingSwitchStore) Get(ctx context.Context, tenant string) (apiconfig.MCPSwitch, error) {
	if s.down {
		return nil, errors.New("keyspace: circuit breaker open")
	}
	return s.MCPSwitchStore.Get(ctx, tenant)
}

// The keyspace client stops for 30 seconds after three slow reads. Tools must not vanish with it.
func TestAStoreThatBlinksKeepsTheLastSwitch(t *testing.T) {
	store := &blinkingSwitchStore{MCPSwitchStore: apiconfig.NewFileMCPSwitchStore(filepath.Join(t.TempDir(), "switch.json"))}
	if err := store.Set(context.Background(), testTenant, apiconfig.MCPSwitch{"Task": {Operations: []string{"create"}}}); err != nil {
		t.Fatal(err)
	}
	a := newAppRigWith(t, appManifest(), WithMCPSwitch(store))
	read := restCall{method: http.MethodGet, target: "/rest/v1/task?select=id"}
	if code, _, body := read.send(t, a, read.token(t)); code != http.StatusOK {
		t.Fatalf("before the store went down: status %d %v, want 200", code, body)
	}

	store.down = true
	if code, _, body := read.send(t, a, read.token(t)); code != http.StatusOK {
		t.Errorf("with the store down: status %d %v, want 200", code, body)
	}
	create := restCall{method: http.MethodPost, target: "/rest/v1/task", body: `{"title":"x"}`}
	if code, _, body := create.send(t, a, create.token(t)); code != http.StatusForbidden || body["error"] != "not_exposed" {
		t.Errorf("an operation switched off before the store went down: status %d %v, want 403 not_exposed", code, body)
	}
}

// Where the switch is kept follows the deployment: the platform keyspace on a managed pod, a file
// beside the API config otherwise, and never a file on a managed pod, whether or not it has a keyspace.
func TestTheSwitchIsKeptWhereTheDeploymentCanKeepIt(t *testing.T) {
	ctx := context.Background()
	on := apiconfig.MCPSwitch{"*": {All: true}}

	managed := &config.Config{Mode: "managed", ManagedProjectRef: "abcdef", ApiConfigPath: filepath.Join(t.TempDir(), "api.json")}
	store := mcpSwitchStore(managed, keyspacetest.New())
	if _, ok := store.(*apiconfig.KeyspaceMCPSwitchStore); !ok {
		t.Fatalf("managed store = %T, want the keyspace one", store)
	}
	if err := store.Set(ctx, "abcdef", on); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Get(ctx, "abcdef"); err != nil || !got["*"].All {
		t.Errorf("tenant abcdef read back %v, %v", got, err)
	}
	if got, err := store.Get(ctx, "other"); err != nil || len(got) != 0 {
		t.Errorf("tenant other saw %v, %v", got, err)
	}

	// No keyspace on a managed pod: the store is still the keyspace one and refuses, so every
	// operation is off, instead of reading an empty file as an empty switch.
	noKeyspace := mcpSwitchStore(managed, nil)
	if _, err := noKeyspace.Get(ctx, "abcdef"); !errors.Is(err, apiconfig.ErrUnavailable) {
		t.Errorf("managed with no keyspace: err = %v, want ErrUnavailable", err)
	}

	dir := t.TempDir()
	dev := &config.Config{Mode: "dev", ApiConfigPath: filepath.Join(dir, "api.json")}
	file := mcpSwitchStore(dev, keyspacetest.New())
	if _, ok := file.(*apiconfig.FileMCPSwitchStore); !ok {
		t.Fatalf("dev store = %T, want the file one", file)
	}
	if err := file.Set(ctx, "local", on); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "mcp-switch.json")); err != nil {
		t.Errorf("the switch file is not beside the API config: %v", err)
	}
}

// pushedAppMCP is what the schema declares, with no switch laid over it, and nothing when there is
// no manifest to ask.
func TestPushedAppMCPIsTheSectionAsPushed(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	pushed := appManifest()
	pushed.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{"Task": {All: true}}

	cases := []struct {
		name string
		d    *Deps
		want *proxy.AppMCP
	}{
		{"no deps", nil, nil},
		{"no manifest source", &Deps{}, nil},
		{"no manifest for the request", &Deps{ManifestFor: func(*http.Request) *proxy.RouteManifest { return nil }}, nil},
		{"a manifest without the section", &Deps{ManifestFor: func(*http.Request) *proxy.RouteManifest { return &proxy.RouteManifest{} }}, nil},
		{"a manifest with the section", &Deps{ManifestFor: func(*http.Request) *proxy.RouteManifest { return pushed }}, pushed.MCPApp},
	}
	for _, c := range cases {
		if got := c.d.pushedAppMCP(req); got != c.want {
			t.Errorf("%s: pushedAppMCP = %v, want %v", c.name, got, c.want)
		}
	}
}
