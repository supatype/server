package apiconfig

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

func appFixture() *proxy.AppMCP {
	return &proxy.AppMCP{Enabled: true, Models: []proxy.AppMCPModel{
		{Model: "Task", Table: "task", Operations: []string{"read", "create", "delete"}},
	}}
}

func stores(t *testing.T) map[string]MCPSwitchStore {
	kv := newKV()
	return map[string]MCPSwitchStore{
		"file":     NewFileMCPSwitchStore(filepath.Join(t.TempDir(), "mcp-switch.json")),
		"keyspace": NewKeyspaceMCPSwitchStore(kv, func(tenant string) string { return "tenant:" + tenant + ":mcp_switch" }),
	}
}

// Each tenant has its own switch: under header tenancy one server answers many.
func TestMCPSwitchStoresKeepTenantsApart(t *testing.T) {
	ctx := context.Background()
	for name, s := range stores(t) {
		if err := s.Set(ctx, "a", MCPSwitch{"Task": {Operations: []string{"delete"}}, "*": {All: true}}); err != nil {
			t.Fatalf("%s: set: %v", name, err)
		}
		a, err := s.Get(ctx, "a")
		if err != nil || !a["*"].All || a["Task"].Operations[0] != "delete" {
			t.Errorf("%s: tenant a = %v, %v", name, a, err)
		}
		if b, err := s.Get(ctx, "b"); err != nil || len(b) != 0 {
			t.Errorf("%s: tenant b saw %v, %v", name, b, err)
		}
		if err := s.Set(ctx, "a", MCPSwitch{}); err != nil {
			t.Fatalf("%s: clear: %v", name, err)
		}
		if a, _ := s.Get(ctx, "a"); len(a) != 0 {
			t.Errorf("%s: cleared switch is %v", name, a)
		}
	}
}

func TestKeyspaceMCPSwitchStoreReportsUnavailable(t *testing.T) {
	s := NewKeyspaceMCPSwitchStore(&fakeKV{data: map[string][]byte{}}, func(string) string { return "k" })
	if _, err := s.Get(context.Background(), "a"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("get err = %v, want ErrUnavailable", err)
	}
	if err := s.Set(context.Background(), "a", MCPSwitch{}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("set err = %v, want ErrUnavailable", err)
	}
}

// What a push writes never resets the switch: the stored value is laid over whichever pushed section
// is current, and an operation the schema drops disappears with it.
func TestOverlaySurvivesAReloadAndNeverWidens(t *testing.T) {
	ctx := context.Background()
	s := NewFileMCPSwitchStore(filepath.Join(t.TempDir(), "sw.json"))
	if err := s.Set(ctx, "a", MCPSwitch{"Task": {Operations: []string{"delete", "publish"}}}); err != nil {
		t.Fatal(err)
	}
	first, err := Overlay(ctx, s, "a", appFixture())
	if err != nil || first.Allows(appFixture().Models[0], "delete") {
		t.Fatalf("delete should be off: %v", err)
	}

	// A push replaces the section wholesale, with its own (empty) disabled_operations.
	reloaded := appFixture()
	reloaded.DisabledOperations = map[string]proxy.DisabledOps{}
	second, _ := Overlay(ctx, s, "a", reloaded)
	if !second.Disabled("Task", "delete") || second.Disabled("Task", "read") {
		t.Errorf("after reload disabled = %v, want delete only", second.DisabledOperations)
	}

	// The schema drops delete: the stored entry now does nothing, and the others stay on.
	dropped := appFixture()
	dropped.Models[0].Operations = []string{"read", "create"}
	third, _ := Overlay(ctx, s, "a", dropped)
	if got := third.Served()[0].Operations; len(got) != 2 {
		t.Errorf("served = %v, want read and create", got)
	}

	// Another tenant is untouched.
	other, _ := Overlay(ctx, s, "b", appFixture())
	if other.Disabled("Task", "delete") {
		t.Error("tenant b inherited tenant a's switch")
	}
}

type brokenStore struct{}

func (brokenStore) Get(context.Context, string) (MCPSwitch, error) { return nil, errors.New("down") }
func (brokenStore) Set(context.Context, string, MCPSwitch) error   { return errors.New("down") }

// A switch that cannot be read turns the app MCP off rather than serving what was narrowed.
func TestOverlayFailsClosed(t *testing.T) {
	got, err := Overlay(context.Background(), brokenStore{}, "a", appFixture())
	if err == nil || len(got.Served()) != 0 {
		t.Errorf("err = %v, served = %d models, want an error and none served", err, len(got.Served()))
	}
	if same, err := Overlay(context.Background(), nil, "a", appFixture()); err != nil || len(same.Served()) != 1 {
		t.Error("a nil store should lay nothing over")
	}
}

func TestKeyspaceMCPSwitchStoreNeverExpires(t *testing.T) {
	kv := newKV()
	s := NewKeyspaceMCPSwitchStore(kv, func(tenant string) string { return "tenant:" + tenant + ":mcp_switch" })
	if err := s.Set(context.Background(), "a", MCPSwitch{"*": {All: true}}); err != nil || kv.lastTTL != 0 {
		t.Errorf("err = %v, ttl = %d, want no expiry", err, kv.lastTTL)
	}
	if _, ok := kv.data["tenant:a:mcp_switch"]; !ok {
		t.Errorf("keys = %v", kv.data)
	}
}

// On a managed deployment whose keyspace is missing or down at startup the switch is unreadable, which
// turns every operation off, not unset, which would turn them all on.
func TestManagedSwitchStoreFailsClosedWithoutAKeyspace(t *testing.T) {
	ctx := context.Background()
	key := func(tenant string) string { return "tenant:" + tenant + ":mcp_switch" }
	down := newKV()
	down.available = false
	for name, kv := range map[string]KV{"no keyspace": nil, "keyspace down": down} {
		s := SelectMCPSwitchStore(true, kv, key, filepath.Join(t.TempDir(), "sw.json"))
		if _, err := s.Get(ctx, "t"); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: Get err = %v, want ErrUnavailable", name, err)
		}
		if err := s.Set(ctx, "t", MCPSwitch{"Task": {All: true}}); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: Set err = %v, want ErrUnavailable", name, err)
		}
		app, err := Overlay(ctx, s, "t", appFixture())
		if err == nil || !app.DisabledOperations["*"].All {
			t.Errorf("%s: overlay = %+v, %v, want every operation off with the error", name, app, err)
		}
	}
	// The keyspace coming up later is picked up, since availability is checked per call.
	late := newKV()
	late.available = false
	s := SelectMCPSwitchStore(true, late, key, "")
	late.available = true
	if err := s.Set(ctx, "t", MCPSwitch{"Task": {All: true}}); err != nil {
		t.Errorf("a keyspace that came up late was not used: %v", err)
	}
	if _, ok := SelectMCPSwitchStore(false, nil, key, filepath.Join(t.TempDir(), "sw.json")).(*FileMCPSwitchStore); !ok {
		t.Error("self-host should keep the file store")
	}
}
