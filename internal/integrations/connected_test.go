package integrations

import (
	"context"
	"errors"
	"testing"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/spec"
)

// storedConnections answers HasConnection from a fixed set of "integration/tenant" keys, standing in
// for the rows that were not removed. Every other store method is left nil: a call would panic, which
// is what a test of Has must never reach.
type storedConnections struct {
	connections.Store
	live map[string]bool
	err  error
}

func (f storedConnections) HasConnection(_ context.Context, integration, tenant string) (bool, error) {
	return f.live[integration+"/"+tenant], f.err
}

func serviceWithStore(t *testing.T, st connections.Store) *Service {
	t.Helper()
	s := newTestService(t, Deps{})
	s.manager = connections.NewManager(st, s.deps.Cipher, func() *spec.Set { return &spec.Set{} }, fixedSecrets{})
	return s
}

func TestTheServiceIsTheConnectedCheckWhenNoneIsGiven(t *testing.T) {
	s := newTestService(t, Deps{})
	if s.deps.Connected != Connected(s) {
		t.Fatalf("Connected = %T, want the service", s.deps.Connected)
	}
}

func TestAGivenConnectedCheckIsKept(t *testing.T) {
	given := serviceWithStore(t, storedConnections{})
	s := newTestService(t, Deps{Connected: given})
	if s.deps.Connected != Connected(given) {
		t.Fatalf("Connected = %T, want the one given", s.deps.Connected)
	}
}

func TestNoTenantIsKnownBeforeTheFeatureIsReady(t *testing.T) {
	s := newTestService(t, Deps{})
	has, err := s.Has(context.Background(), "accounts", "tenant1")
	if has || err != nil {
		t.Errorf("Has = %v, %v; want false, nil", has, err)
	}
}

func TestATenantWithALiveStoredConnectionIsKnown(t *testing.T) {
	s := serviceWithStore(t, storedConnections{live: map[string]bool{"accounts/tenant1": true}})
	has, err := s.Has(context.Background(), "accounts", "tenant1")
	if !has || err != nil {
		t.Errorf("Has = %v, %v; want true, nil", has, err)
	}
}

func TestATenantWithNoLiveConnectionIsNotKnown(t *testing.T) {
	s := serviceWithStore(t, storedConnections{live: map[string]bool{"accounts/tenant1": true}})
	has, err := s.Has(context.Background(), "accounts", "tenant2")
	if has || err != nil {
		t.Errorf("Has = %v, %v; want false, nil", has, err)
	}
}

func TestAStoreFailureIsReportedNotTreatedAsKnown(t *testing.T) {
	boom := errors.New("store down")
	s := serviceWithStore(t, storedConnections{err: boom})
	has, err := s.Has(context.Background(), "accounts", "tenant1")
	if has || !errors.Is(err, boom) {
		t.Errorf("Has = %v, %v; want false, the store error", has, err)
	}
}

// Connected is the events package's interface, named here so the tests above read as one.
type Connected = interface {
	Has(ctx context.Context, integration, tenant string) (bool, error)
}
