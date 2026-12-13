package connections

import (
	"context"
	"testing"
)

type connectedCall struct{ integration, tenant string }

func TestASavedConnectionIsAnnouncedOnceToTheFirstCopyHook(t *testing.T) {
	var got []connectedCall
	m := newTestManager(t, newFakeStore(), onCipher(t), mapSecrets{}).
		WithOnConnected(func(_ context.Context, integration, tenant string) {
			got = append(got, connectedCall{integration, tenant})
		})
	if _, err := m.Save(context.Background(), SaveRequest{Integration: "stored", Tenant: "t1", KeyKind: "token-exchange", Key: plainKey}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (connectedCall{"stored", "t1"}) {
		t.Errorf("announced = %v, want one call for stored/t1", got)
	}
}

func TestAConnectionThatWasNotSavedIsNotAnnounced(t *testing.T) {
	called := false
	// Encryption off refuses to store a key, so nothing was saved.
	m := newTestManager(t, newFakeStore(), mustCipher(t, "", "", nil), mapSecrets{}).
		WithOnConnected(func(context.Context, string, string) { called = true })
	if _, err := m.Save(context.Background(), SaveRequest{Integration: "stored", Tenant: "t1", KeyKind: "token-exchange", Key: plainKey}); err == nil {
		t.Fatal("want the save to be refused")
	}
	if called {
		t.Error("the hook must only hear about a connection that exists")
	}
}
