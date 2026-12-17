package store

import (
	"context"
	"testing"
	"time"
)

func syncRowCount(t *testing.T, s *Store, integration, tenant string) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(),
		`select count(*) from integrations.sync_state where integration = $1 and tenant = $2`,
		integration, tenant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestReconcileSyncStateAddsMissingSourcesOnlyForStoredConnections(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	putOne(t, s, "t1", "static", time.Now().Add(time.Hour))
	putOne(t, s, "t2", "static", time.Now().Add(time.Hour))

	lock, err := s.LockConnection(ctx, "acme", "t2", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if err := s.EnsureSyncState(ctx, "acme", "t1", []string{"orders"}); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimSync(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim orders: %+v, %v", claimed, err)
	}
	if err := s.FinishSync(ctx, claimed[0].SyncKey); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureSyncState(ctx, "acme", "t1", []string{"carts"}); err != nil {
		t.Fatal(err)
	}
	claimed, err = s.ClaimSync(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].Table != "carts" {
		t.Fatalf("claim carts: %+v, %v", claimed, err)
	}
	if err := s.DeferSync(ctx, claimed[0].SyncKey, time.Now().Add(time.Hour), 3, "waiting"); err != nil {
		t.Fatal(err)
	}

	if err := s.EnsureMissingSyncState(ctx, "acme", []string{"orders", "carts", "customers"}); err != nil {
		t.Fatal(err)
	}
	if status, cursor, attempts := syncStatus(t, s, copyKey("orders")); status != SyncIdle || cursor != "" || attempts != 0 {
		t.Errorf("orders = %s %q %d, want the finished row left alone", status, cursor, attempts)
	}
	if status, cursor, attempts := syncStatus(t, s, copyKey("carts")); status != SyncDue || cursor != "" || attempts != 3 {
		t.Errorf("carts = %s %q %d, want the deferred row left alone", status, cursor, attempts)
	}
	if status, cursor, attempts := syncStatus(t, s, copyKey("customers")); status != SyncDue || cursor != "" || attempts != 0 {
		t.Errorf("customers = %s %q %d, want a new due row", status, cursor, attempts)
	}
	if n := syncRowCount(t, s, "acme", "t2"); n != 0 {
		t.Errorf("removed connection got %d rows", n)
	}
}
