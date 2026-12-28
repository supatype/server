package apiconfig

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLastKnownSwitchBridgesAStoreThatCannotBeRead(t *testing.T) {
	ctx := context.Background()
	kv := newKV()
	store := NewKeyspaceMCPSwitchStore(kv, func(tenant string) string { return tenant })
	clock := time.Now()
	reader := NewLastKnownMCPSwitch(store)
	reader.(*LastKnownMCPSwitch).now = func() time.Time { return clock }

	if err := store.Set(ctx, "a", MCPSwitch{"Task": {Operations: []string{"delete"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Get(ctx, "a"); err != nil {
		t.Fatal(err)
	}

	kv.getErr = errors.New("circuit open")
	clock = clock.Add(lastKnownSwitchFor)
	app, err := Overlay(ctx, reader, "a", appFixture())
	if err != nil || !app.Disabled("Task", "delete") || app.Disabled("Task", "read") {
		t.Errorf("within the limit disabled = %v, %v, want what was last read", app.DisabledOperations, err)
	}
	if _, err := reader.Get(ctx, "b"); !errors.Is(err, kv.getErr) {
		t.Errorf("a tenant never read: err = %v, want the store's", err)
	}

	clock = clock.Add(time.Second)
	if _, err := reader.Get(ctx, "a"); !errors.Is(err, kv.getErr) {
		t.Errorf("past the limit: err = %v, want the store's", err)
	}

	kv.getErr = nil
	if err := store.Set(ctx, "a", MCPSwitch{"*": {All: true}}); err != nil {
		t.Fatal(err)
	}
	if sw, err := reader.Get(ctx, "a"); err != nil || !sw["*"].All {
		t.Errorf("once readable again: %v, %v, want the new switch", sw, err)
	}
}

func TestLastKnownSwitchOfNoStoreIsNoStore(t *testing.T) {
	if got := NewLastKnownMCPSwitch(nil); got != nil {
		t.Errorf("got %v, want nil", got)
	}
}
