package connections

import (
	"context"
	"errors"
	"testing"

	"github.com/supatype/server/internal/integrations/store"
)

func savedTenant(t *testing.T, r *handoutRig, tenant string, values map[string]any) {
	t.Helper()
	r.save("acme", tenant, nil)
	if err := r.manager.SaveSessionValues(context.Background(), "acme", tenant, values); err != nil {
		t.Fatal(err)
	}
}

func TestSessionValuesAreSavedAndReadBackThroughTheManager(t *testing.T) {
	r := newHandoutRig(t, mapSecrets{})
	ctx := context.Background()
	savedTenant(t, r, "one.example.test", map[string]any{"account_id": "acct-42"})
	got, err := r.manager.SessionValues(ctx, "acme", "one.example.test")
	if err != nil || got["account_id"] != "acct-42" {
		t.Fatalf("got %v %v", got, err)
	}
	if _, err := r.manager.SessionValues(ctx, "acme", "ghost.example.test"); !errors.Is(err, ErrNoConnection) {
		t.Errorf("a tenant with no connection: %v", err)
	}
	if err := r.manager.SaveSessionValues(ctx, "acme", "ghost.example.test", map[string]any{"a": "b"}); !errors.Is(err, ErrNoConnection) {
		t.Errorf("saving for a tenant with no connection: %v", err)
	}
}

func TestAValueResolvesToTheOneActiveConnectionHoldingIt(t *testing.T) {
	r := newHandoutRig(t, mapSecrets{})
	ctx := context.Background()
	savedTenant(t, r, "one.example.test", map[string]any{"account_id": "acct-42"})
	savedTenant(t, r, "two.example.test", map[string]any{"account_id": "acct-7"})
	got, err := r.manager.TenantHolding(ctx, "acme", "account_id", "acct-42")
	if err != nil || got != "one.example.test" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestAValueNobodyHoldsIsNoConnectionAndASharedOneIsAmbiguous(t *testing.T) {
	r := newHandoutRig(t, mapSecrets{})
	ctx := context.Background()
	savedTenant(t, r, "one.example.test", map[string]any{"account_id": 42})
	savedTenant(t, r, "two.example.test", map[string]any{"account_id": "42"})
	if _, err := r.manager.TenantHolding(ctx, "acme", "account_id", "nope"); !errors.Is(err, store.ErrNoConnection) {
		t.Errorf("want no connection, got %v", err)
	}
	if _, err := r.manager.TenantHolding(ctx, "acme", "account_id", "42"); !errors.Is(err, ErrAmbiguousMatch) {
		t.Errorf("a number and its string form are the same value: %v", err)
	}
	r.st.failNth("holding", 1)
	if _, err := r.manager.TenantHolding(ctx, "acme", "account_id", "42"); !errors.Is(err, errInjected) {
		t.Errorf("a store failure is passed on: %v", err)
	}
}
