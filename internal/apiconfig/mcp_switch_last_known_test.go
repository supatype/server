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

func TestLastKnownSwitchForgetsTenantsTooOldToServe(t *testing.T) {
	ctx := context.Background()
	clock := time.Now()
	l := NewLastKnownMCPSwitch(NewKeyspaceMCPSwitchStore(newKV(), func(tenant string) string { return tenant })).(*LastKnownMCPSwitch)
	l.now = func() time.Time { return clock }
	_, _ = l.Get(ctx, "old")
	clock = clock.Add(lastKnownSwitchFor + time.Second)
	_, _ = l.Get(ctx, "new")
	if _, ok := l.known["old"]; ok || len(l.known) != 1 {
		t.Errorf("known = %v, want only the new tenant", l.known)
	}
}

// slowSwitch answers with sw after during has run.
type slowSwitch struct {
	sw     MCPSwitch
	during func()
}

func (s *slowSwitch) Get(context.Context, string) (MCPSwitch, error) {
	if s.sw == nil {
		return nil, errors.New("down")
	}
	sw, during := s.sw, s.during
	if s.during = nil; during != nil {
		during()
	}
	return sw, nil
}

func TestLastKnownSwitchIsNotReplacedByAnOlderSlowRead(t *testing.T) {
	ctx := context.Background()
	clock := time.Now()
	store := &slowSwitch{sw: MCPSwitch{}}
	l := NewLastKnownMCPSwitch(store).(*LastKnownMCPSwitch)
	l.now = func() time.Time { return clock }
	store.during = func() {
		clock = clock.Add(time.Second)
		store.sw = MCPSwitch{"*": {All: true}}
		_, _ = l.Get(ctx, "a")
	}
	_, _ = l.Get(ctx, "a")

	store.sw = nil
	if sw, err := l.Get(ctx, "a"); err != nil || !sw["*"].All {
		t.Errorf("last known = %v, %v, want the newer switch", sw, err)
	}
}
