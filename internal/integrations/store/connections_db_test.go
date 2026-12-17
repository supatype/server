package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func strp(s string) *string { return &s }

func timep(t time.Time) *time.Time { return &t }

// sealWith seals every value with the row id, so a test can tell the id the row was sealed against.
func sealWith(seen *string) SealFunc {
	return func(rowID string) (Sealed, error) {
		*seen = rowID
		return Sealed{Key: strp("key:" + rowID), Renewal: strp("renewal:" + rowID), KeyID: strp("k1")}, nil
	}
}

func putOne(t *testing.T, s *Store, tenant, kind string, expires time.Time) *Connection {
	t.Helper()
	var seen string
	c, err := s.PutConnection(context.Background(), PutConnection{
		Integration: "acme", Tenant: tenant, KeyKind: kind, KeyExpiresAt: &expires, Seal: sealWith(&seen),
	})
	if err != nil {
		t.Fatalf("put %s: %v", tenant, err)
	}
	return c
}

func TestStoringAConnectionSealsItAgainstItsOwnRowAndReadsBack(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	expires := time.Now().Add(time.Hour)
	var sealedFor string
	put, err := s.PutConnection(ctx, PutConnection{
		Integration: "acme", Tenant: "account-1.example.test", KeyKind: "token-exchange",
		Scopes: []string{"read", "write"}, KeyExpiresAt: &expires, RenewalExpiresAt: &expires, Seal: sealWith(&sealedFor),
	})
	if err != nil {
		t.Fatal(err)
	}
	if sealedFor == "" || sealedFor != put.ID {
		t.Errorf("sealed against %q, the row is %q", sealedFor, put.ID)
	}
	got, err := s.GetConnection(ctx, "acme", "account-1.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != put.ID || got.State != ConnectionActive || got.KeyKind != "token-exchange" || len(got.Scopes) != 2 {
		t.Errorf("row = %+v", got)
	}
	if got.KeySealed == nil || *got.KeySealed != "key:"+put.ID || got.RenewalSealed == nil || *got.RenewalSealed != "renewal:"+put.ID {
		t.Errorf("sealed columns = %v, %v", got.KeySealed, got.RenewalSealed)
	}
	if got.KeyID == nil || *got.KeyID != "k1" || got.KeyExpiresAt == nil || got.RenewalExpiresAt == nil || got.LastRenewedAt == nil {
		t.Errorf("key id and times = %+v", got)
	}
	if got.KeySwap != nil {
		t.Errorf("a new connection carries a swap: %+v", got.KeySwap)
	}
}

func TestStoringAConnectionAgainReplacesTheKeyOnTheSameRowAndActivatesIt(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	first := putOne(t, s, "t1", "oauth-code", time.Now().Add(time.Hour))
	lock, err := s.LockConnection(ctx, "acme", "t1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.SetState(ctx, ConnectionNeedsReauth); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	again := putOne(t, s, "t1", "token-exchange", time.Now().Add(2*time.Hour))
	if again.ID != first.ID {
		t.Errorf("a replaced key moved to row %s from %s", again.ID, first.ID)
	}
	if again.State != ConnectionActive || again.KeyKind != "token-exchange" {
		t.Errorf("replaced row = %+v", again)
	}
}

func TestAStoredConnectionIsKnownUntilItIsRemoved(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	if has, err := s.HasConnection(ctx, "acme", "t1"); err != nil || has {
		t.Fatalf("before any key: has=%v err=%v", has, err)
	}
	if _, err := s.GetConnection(ctx, "acme", "t1"); !errors.Is(err, ErrNoConnection) {
		t.Errorf("want ErrNoConnection, got %v", err)
	}
	putOne(t, s, "t1", "oauth-code", time.Now().Add(time.Hour))
	if has, err := s.HasConnection(ctx, "acme", "t1"); err != nil || !has {
		t.Fatalf("after a key: has=%v err=%v", has, err)
	}

	lock, err := s.LockConnection(ctx, "acme", "t1", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.SetState(ctx, ConnectionNeedsReauth); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if has, _ := s.HasConnection(ctx, "acme", "t1"); !has {
		t.Error("a connection that needs a new sign-in is still a known tenant")
	}

	lock, err = s.LockConnection(ctx, "acme", "t1", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if has, _ := s.HasConnection(ctx, "acme", "t1"); has {
		t.Error("a removed connection still counts")
	}
	got, err := s.GetConnection(ctx, "acme", "t1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != ConnectionRemoved || got.KeySealed != nil || got.RenewalSealed != nil || got.KeyExpiresAt != nil || got.KeyID != nil {
		t.Errorf("removed row keeps secrets: %+v", got)
	}
}

func TestStoringAConnectionRefusesWhatCannotBeStored(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	var seen string
	cases := []struct {
		name string
		in   PutConnection
		want string
	}{
		{"no seal function", PutConnection{Integration: "acme", KeyKind: "static"}, "no seal function"},
		{"a key kind the table does not allow", PutConnection{Integration: "acme", KeyKind: "bogus", Seal: sealWith(&seen)}, "claim connection"},
		{"a seal that fails", PutConnection{Integration: "acme", KeyKind: "static", Seal: func(string) (Sealed, error) {
			return Sealed{}, errors.New("no key available")
		}}, "seal key"},
	}
	for _, tc := range cases {
		if _, err := s.PutConnection(ctx, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want an error with %q, got %v", tc.name, tc.want, err)
		}
	}
	if has, _ := s.HasConnection(ctx, "acme", ""); has {
		t.Error("a refused put left a row behind")
	}
}

func TestAConnectionRowThatCannotBeDecodedIsReportedNotHidden(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	sqlExec(t, s, `insert into integrations.connections (integration, tenant, key_kind, key_swap)
		values ('acme', 'broken', 'static', '"not an object"')`)
	if _, err := s.GetConnection(ctx, "acme", "broken"); err == nil || !strings.Contains(err.Error(), "read connection") {
		t.Errorf("get: %v", err)
	}
	if _, err := s.LockConnection(ctx, "acme", "broken", false); err == nil || !strings.Contains(err.Error(), "lock connection") {
		t.Errorf("lock: %v", err)
	}
}

func TestListingDueConnectionsSkipsStaticFreshAndInFlightKeys(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	now := time.Now()
	putOne(t, s, "due", "token-exchange", now.Add(-time.Hour))
	putOne(t, s, "fresh", "token-exchange", now.Add(time.Hour))
	putOne(t, s, "static", "static", now.Add(-time.Hour))
	putOne(t, s, "swap-fresh", "token-exchange", now.Add(-2*time.Hour))
	putOne(t, s, "swap-stale", "token-exchange", now.Add(-3*time.Hour))
	putOne(t, s, "kept", "oauth-code", now.Add(time.Hour))
	swap := `update integrations.connections
		set key_swap = jsonb_build_object('state', 'attempted', 'attempted_at', $2::timestamptz) where tenant = $1`
	sqlExec(t, s, swap, "swap-fresh", now)
	sqlExec(t, s, swap, "swap-stale", now.Add(-24*time.Hour))
	sqlExec(t, s, `update integrations.connections set last_renewed_at = $1 where tenant = 'kept'`, now.Add(-10*24*time.Hour))

	q := DueQuery{Integration: "acme", ExpiresBefore: now, SwapStaleBefore: now.Add(-time.Hour), Limit: 10}
	got, err := s.DueConnections(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if tenants(got) != "swap-stale,due" {
		t.Errorf("due = %s, want the abandoned swap then the expired key", tenants(got))
	}

	q.KeptBefore = timep(now.Add(-24 * time.Hour))
	if got, err = s.DueConnections(ctx, q); err != nil || tenants(got) != "swap-stale,due,kept" {
		t.Errorf("with a keep-alive cut-off: %s, %v", tenants(got), err)
	}

	q.Limit = 1
	if got, err = s.DueConnections(ctx, q); err != nil || tenants(got) != "swap-stale" {
		t.Errorf("limited to one: %s, %v", tenants(got), err)
	}
}

func tenants(refs []ConnectionRef) string {
	var out []string
	for _, r := range refs {
		out = append(out, r.Tenant)
	}
	return strings.Join(out, ",")
}

func TestLockingAConnectionKeepsAnotherReplicaOffUnlessItWaits(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	putOne(t, s, "t1", "oauth-code", time.Now().Add(time.Hour))

	held, err := s.LockConnection(ctx, "acme", "t1", false)
	if err != nil {
		t.Fatal(err)
	}
	if held.Row().Tenant != "t1" {
		t.Errorf("row = %+v", held.Row())
	}
	if _, err := s.LockConnection(ctx, "acme", "t1", false); !errors.Is(err, ErrConnectionLocked) {
		t.Errorf("a held row: want ErrConnectionLocked, got %v", err)
	}
	if _, err := s.LockConnection(ctx, "acme", "nobody", false); !errors.Is(err, ErrNoConnection) {
		t.Errorf("a missing row: want ErrNoConnection, got %v", err)
	}

	waited := make(chan error, 1)
	go func() {
		l, err := s.LockConnection(ctx, "acme", "t1", true)
		if err == nil {
			l.Rollback(ctx)
		}
		waited <- err
	}()
	select {
	case err := <-waited:
		t.Fatalf("a waiting lock did not wait: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	held.Rollback(ctx)
	select {
	case err := <-waited:
		if err != nil {
			t.Errorf("the waiting lock failed once the row was free: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting lock never got the row")
	}
}

func TestRenewingAConnectionWritesTheNewKeyAndKeepsWhatTheAnswerLeftOut(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	put := putOne(t, s, "t1", "token-exchange", time.Now().Add(time.Hour))
	renewalSealed := *put.RenewalSealed
	next := time.Now().Add(3 * time.Hour)

	lock, err := s.LockConnection(ctx, "acme", "t1", true)
	if err != nil {
		t.Fatal(err)
	}
	// An answer with no new renewal secret leaves the old one, and no scopes leaves the old scopes.
	err = lock.Update(ctx, ConnectionUpdate{Sealed: Sealed{Key: strp("key-2"), KeyID: strp("k2")}, KeyExpiresAt: &next})
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetConnection(ctx, "acme", "t1")
	if *got.KeySealed != "key-2" || *got.KeyID != "k2" || *got.RenewalSealed != renewalSealed {
		t.Errorf("after a renewal without a new secret: %+v", got)
	}

	lock, err = s.LockConnection(ctx, "acme", "t1", true)
	if err != nil {
		t.Fatal(err)
	}
	// A row whose scopes were never read still stores an empty list, not null.
	lock.(*pgLock).row.Scopes = nil
	swap := KeySwap{State: KeySwapDone, AttemptedAt: time.Now().UTC()}
	err = lock.Update(ctx, ConnectionUpdate{
		Sealed: Sealed{Key: strp("key-3"), Renewal: strp("renewal-3")}, KeyExpiresAt: &next, RenewalExpiresAt: &next, KeySwap: &swap,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.SetKeySwap(ctx, KeySwap{State: KeySwapFailed, AttemptedAt: swap.AttemptedAt}); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetConnection(ctx, "acme", "t1")
	if *got.RenewalSealed != "renewal-3" || got.RenewalExpiresAt == nil || got.KeySwap == nil || got.KeySwap.State != KeySwapFailed {
		t.Errorf("after a renewal with a new secret: %+v", got)
	}

	lock, err = s.LockConnection(ctx, "acme", "t1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Update(ctx, ConnectionUpdate{Sealed: Sealed{Key: strp("key-4")}, Scopes: []string{"read"}}); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.GetConnection(ctx, "acme", "t1"); len(got.Scopes) != 1 || got.Scopes[0] != "read" {
		t.Errorf("scopes = %v", got.Scopes)
	}
}

func TestAConnectionChangeThatIsRolledBackIsNeverSeen(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	putOne(t, s, "t1", "oauth-code", time.Now().Add(time.Hour))
	lock, err := s.LockConnection(ctx, "acme", "t1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.SetState(ctx, ConnectionNeedsReauth); err != nil {
		t.Fatal(err)
	}
	lock.Rollback(ctx)
	if got, _ := s.GetConnection(ctx, "acme", "t1"); got.State != ConnectionActive {
		t.Errorf("state = %s after a rollback", got.State)
	}
}

func TestAFinishedConnectionLockRefusesFurtherWork(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	putOne(t, s, "t1", "oauth-code", time.Now().Add(time.Hour))
	lock, err := s.LockConnection(ctx, "acme", "t1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	lock.Rollback(ctx) // safe after a commit
	steps := map[string]error{
		"update":       lock.Update(ctx, ConnectionUpdate{}),
		"set state":    lock.SetState(ctx, ConnectionNeedsReauth),
		"set swap":     lock.SetKeySwap(ctx, KeySwap{State: KeySwapAttempted}),
		"remove":       lock.Remove(ctx),
		"commit twice": lock.Commit(ctx),
	}
	for name, err := range steps {
		if err == nil {
			t.Errorf("%s on a finished lock succeeded", name)
		}
	}
}

func TestWorkingOutWhyARowWasNotLockedReportsAFailedLookup(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.missingOrLocked(ctx, tx, "acme", "t1"); err == nil || !strings.Contains(err.Error(), "look up connection") {
		t.Errorf("got %v", err)
	}
}

func TestEveryConnectionCallReportsAPoolThatIsGone(t *testing.T) {
	s := closedStore(t)
	ctx := context.Background()
	calls := map[string]error{}
	_, calls["get"] = s.GetConnection(ctx, "acme", "t1")
	_, calls["has"] = s.HasConnection(ctx, "acme", "t1")
	_, calls["put"] = s.PutConnection(ctx, PutConnection{Integration: "acme", KeyKind: "static", Seal: sealWith(new(string))})
	_, calls["due"] = s.DueConnections(ctx, DueQuery{Integration: "acme"})
	_, calls["lock"] = s.LockConnection(ctx, "acme", "t1", false)
	_, calls["insert event"] = s.InsertEvent(ctx, NewEvent{Integration: "acme", EventID: "e1", Body: []byte(`{}`)})
	_, calls["leader"] = s.WithLeader(ctx, func(context.Context) error { return nil })
	for name, err := range calls {
		if err == nil {
			t.Errorf("%s on a closed pool succeeded", name)
		}
	}
}

func TestListingDueConnectionsWithSwapPicksLongLivedKeysAndStaleAttempts(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	now := time.Now()
	for _, tenant := range []string{"long", "long-failed", "long-done", "long-fresh", "long-stale", "expiring-failed", "expiring-stale"} {
		putOne(t, s, tenant, "token-exchange", now.Add(time.Hour))
	}
	sqlExec(t, s, `update integrations.connections set key_expires_at = null where tenant like 'long%'`)
	set := `update integrations.connections set key_swap = jsonb_build_object('state', $2::text, 'attempted_at', $3::timestamptz) where tenant = $1`
	sqlExec(t, s, set, "long-failed", KeySwapFailed, now.Add(-time.Hour))
	sqlExec(t, s, set, "long-done", KeySwapDone, now.Add(-time.Hour))
	sqlExec(t, s, set, "long-fresh", KeySwapAttempted, now)
	sqlExec(t, s, set, "long-stale", KeySwapAttempted, now.Add(-24*time.Hour))
	sqlExec(t, s, set, "expiring-failed", KeySwapFailed, now.Add(-time.Hour))
	sqlExec(t, s, set, "expiring-stale", KeySwapAttempted, now.Add(-24*time.Hour))

	q := DueQuery{Integration: "acme", ExpiresBefore: now, SwapStaleBefore: now.Add(-time.Hour), Limit: 10}
	if got, err := s.DueConnections(ctx, q); err != nil || tenants(got) != "" {
		t.Errorf("without Swap: %s, %v", tenants(got), err)
	}
	q.Swap = true
	got, err := s.DueConnections(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if !sameSet(tenants(got), "long,long-failed,long-stale,expiring-stale") {
		t.Errorf("with Swap: %s", tenants(got))
	}
}

func sameSet(got, want string) bool {
	a, b := strings.Split(got, ","), strings.Split(want, ",")
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func TestStoringAConnectionAgainClearsTheKeySwapRecord(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	putOne(t, s, "t1", "token-exchange", time.Now().Add(time.Hour))
	sqlExec(t, s, `update integrations.connections set state = 'needs_reauth',
		key_swap = jsonb_build_object('state', 'attempted', 'attempted_at', now() - interval '1 day') where tenant = 't1'`)
	got := putOne(t, s, "t1", "token-exchange", time.Now().Add(time.Hour))
	if got.KeySwap != nil || got.State != ConnectionActive {
		t.Fatalf("sign-in left swap = %+v state = %q", got.KeySwap, got.State)
	}
	got, err := s.GetConnection(ctx, "acme", "t1")
	if err != nil || got.KeySwap != nil {
		t.Fatalf("stored swap = %+v, %v", got, err)
	}
}

func TestResetConnectionClearsSecretsAndReportsWhetherARowChanged(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	put := putOne(t, s, "t1", "token-exchange", time.Now().Add(time.Hour))

	changed, err := s.ResetConnection(ctx, "acme", "t1")
	if err != nil || !changed {
		t.Fatalf("first reset = %v, %v", changed, err)
	}
	got, err := s.GetConnection(ctx, "acme", "t1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != put.ID || got.State != ConnectionRemoved || got.KeySealed != nil || got.RenewalSealed != nil || got.KeyExpiresAt != nil || got.RenewalExpiresAt != nil || got.KeyID != nil {
		t.Errorf("reset row = %+v", got)
	}
	if changed, err := s.ResetConnection(ctx, "acme", "t1"); err != nil || changed {
		t.Errorf("second reset = %v, %v; want false, nil", changed, err)
	}
	again := putOne(t, s, "t1", "token-exchange", time.Now().Add(time.Hour))
	if again.ID != put.ID || again.State != ConnectionActive {
		t.Errorf("sign-in after reset = %+v", again)
	}
}
