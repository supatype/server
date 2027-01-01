package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func putPasted(t *testing.T, s *Store, key string, kept *PastedDetails) *Connection {
	t.Helper()
	c, err := s.PutConnection(context.Background(), PutConnection{
		Integration: "acme", KeyKind: "pasted", Pasted: kept,
		Seal: func(string) (Sealed, error) {
			return Sealed{Key: strp(key), EventSecret: strp("events:" + key), KeyID: strp("k1")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAPastedKeyKeepsWhatBelongsToItAndSaysWhatItReplaced(t *testing.T) {
	s := migratedStore(t)
	first := putPasted(t, s, "one", &PastedDetails{
		Details: json.RawMessage(`{"last4": "0001"}`), SetupState: json.RawMessage(`{"address": "we_1"}`), ConnectedBy: "user-7",
	})
	if first.Replaced != nil || first.ConnectedBy == nil || *first.ConnectedBy != "user-7" || first.ConnectedAt == nil {
		t.Errorf("first = %+v", first)
	}
	second := putPasted(t, s, "two", nil)
	if second.ID != first.ID || second.Replaced == nil || *second.Replaced.KeySealed != "one" || string(second.Replaced.SetupState) != `{"address": "we_1"}` {
		t.Fatalf("replaced = %+v", second.Replaced)
	}
	if string(second.Details) != `{}` || string(second.SetupState) != `{}` || second.ConnectedBy != nil || *second.EventSecretSealed != "events:two" {
		t.Errorf("what belonged to the old key stayed: %+v", second)
	}
	// A key of another kind leaves none of it behind.
	if other := putOne(t, s, "", "oauth-code", time.Now()); other.EventSecretSealed != nil || other.ConnectedAt != nil {
		t.Errorf("other kind = %+v", other)
	}
}

func TestRemovingAPastedKeyNeedsTheKeyItWasReadWithAndStopsTheCatchUp(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	first := putPasted(t, s, "one", nil)
	second := putPasted(t, s, "two", nil)
	if err := s.RestartCatchUp(ctx, "acme", ""); err != nil {
		t.Fatal(err)
	}
	if removed, err := s.RemovePasted(ctx, first); removed || err != nil {
		t.Fatalf("a replaced key removed its successor: %v %v", removed, err)
	}
	if removed, err := s.RemovePasted(ctx, second); !removed || err != nil {
		t.Fatalf("removed = %v, %v", removed, err)
	}
	got, err := s.GetConnection(ctx, "acme", "")
	if err != nil || got.State != ConnectionRemoved || got.KeySealed != nil || got.EventSecretSealed != nil || got.ConnectedAt != nil {
		t.Errorf("after = %+v, %v", got, err)
	}
	if run, err := s.CatchUp(ctx, "acme", ""); run != nil || err != nil {
		t.Errorf("catch-up = %+v, %v", run, err)
	}
	if putPasted(t, s, "three", nil).Replaced != nil {
		t.Error("connecting again after a removal replaced something")
	}
}

func TestEveryWayOfRemovingAConnectionClearsTheEventSecret(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	for name, remove := range map[string]func() error{
		"reset": func() error { _, err := s.ResetConnection(ctx, "acme", ""); return err },
		"lock": func() error {
			lock, err := s.LockConnection(ctx, "acme", "", true)
			if err != nil {
				return err
			}
			if err := lock.Remove(ctx); err != nil {
				return err
			}
			return lock.Commit(ctx)
		},
	} {
		putPasted(t, s, name, nil)
		if err := remove(); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.GetConnection(ctx, "acme", ""); got.EventSecretSealed != nil || got.KeySealed != nil {
			t.Errorf("%s left %+v", name, got)
		}
	}
}

func TestACatchUpRunsKeepsItsPlaceAndStartsOverForANewKey(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	putPasted(t, s, "one", nil)
	for range 2 {
		if err := s.EnsureCatchUp(ctx, "acme"); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.ClaimPhases(ctx, PeriodicPhases, 10, time.Minute)
	if err != nil || len(rows) != 1 || rows[0].Phase != PhaseCatchUp || rows[0].Cursor != "" {
		t.Fatalf("claimed %+v, %v", rows, err)
	}
	if err := s.CatchUpNow(ctx, "acme", ""); err != nil {
		t.Fatal(err)
	}
	if run, _ := s.CatchUp(ctx, "acme", ""); run.Status != SyncRunning || run.CompletedAt != nil {
		t.Errorf("a running catch-up was moved: %+v", run)
	}
	if err := s.CompletePhase(ctx, rows[0].SyncKey, time.Now().Add(time.Hour), "place"); err != nil {
		t.Fatal(err)
	}
	if run, _ := s.CatchUp(ctx, "acme", ""); run.Status != SyncDue || run.CompletedAt == nil || time.Until(run.NextAt) < time.Minute {
		t.Errorf("after the run: %+v", run)
	}
	if err := s.CatchUpNow(ctx, "acme", ""); err != nil {
		t.Fatal(err)
	}
	if rows, _ = s.ClaimPhases(ctx, PeriodicPhases, 10, time.Minute); len(rows) != 1 || rows[0].Cursor != "place" {
		t.Errorf("checking now lost the place: %+v", rows)
	}
	if err := s.RestartCatchUp(ctx, "acme", ""); err != nil {
		t.Fatal(err)
	}
	// The run that was going is told to stop, and what it still writes must not move the new one.
	if err := s.SaveSyncProgress(ctx, rows[0].SyncKey, "old page"); !errors.Is(err, ErrNotRunning) {
		t.Errorf("a replaced run was let go on: %v", err)
	}
	if err := s.CompletePhase(ctx, rows[0].SyncKey, time.Now().Add(time.Hour), "old place"); err != nil {
		t.Fatal(err)
	}
	if rows, _ = s.ClaimPhases(ctx, PeriodicPhases, 10, time.Minute); len(rows) != 1 || rows[0].Cursor != "" {
		t.Errorf("a new key kept the old place: %+v", rows)
	}
}

func TestEveryPastedCallReportsAPoolThatIsGone(t *testing.T) {
	s := closedStore(t)
	ctx := context.Background()
	_, removeErr := s.RemovePasted(ctx, &Connection{KeySealed: strp("x")})
	_, readErr := s.CatchUp(ctx, "acme", "")
	for name, err := range map[string]error{
		"remove": removeErr, "read": readErr, "restart": s.RestartCatchUp(ctx, "acme", ""),
		"now": s.CatchUpNow(ctx, "acme", ""), "ensure": s.EnsureCatchUp(ctx, "acme"),
	} {
		if err == nil {
			t.Errorf("%s on a closed pool succeeded", name)
		}
	}
}

func TestWhatSetupKeptIsReadBackUntilTheKeyGoes(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	if state, err := s.SetupState(ctx, "acme", ""); state != nil || err != nil {
		t.Fatalf("with nothing connected = %s, %v", state, err)
	}
	row := putPasted(t, s, "one", &PastedDetails{SetupState: json.RawMessage(`{"address": "we_1"}`)})
	if state, err := s.SetupState(ctx, "acme", ""); string(state) != `{"address": "we_1"}` || err != nil {
		t.Errorf("state = %s, %v", state, err)
	}
	if _, err := s.RemovePasted(ctx, row); err != nil {
		t.Fatal(err)
	}
	if state, err := s.SetupState(ctx, "acme", ""); string(state) != `{}` || err != nil {
		t.Errorf("after the key went = %s, %v", state, err)
	}
	s.Close()
	if _, err := s.SetupState(ctx, "acme", ""); err == nil {
		t.Error("a store that cannot be read gave no error")
	}
}

func TestASiteAddressOutlivesAReplacedKeyAndNotARemovedOne(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	if changed, err := s.SetSiteAddress(ctx, "acme", "", "https://a.test"); changed || err != nil {
		t.Errorf("with no connection: %v %v", changed, err)
	}
	putPasted(t, s, "one", &PastedDetails{SiteAddress: "https://a.test"})
	if c := putPasted(t, s, "two", &PastedDetails{}); c.SiteAddress == nil || *c.SiteAddress != "https://a.test" {
		t.Errorf("after a replacement: %v", c.SiteAddress)
	}
	if changed, err := s.SetSiteAddress(ctx, "acme", "", "https://b.test"); !changed || err != nil {
		t.Fatalf("change: %v %v", changed, err)
	}
	c, err := s.GetConnection(ctx, "acme", "")
	if err != nil || *c.SiteAddress != "https://b.test" || *c.KeySealed != "two" {
		t.Errorf("changed = %+v, %v", c, err)
	}
	if _, err := s.RemovePasted(ctx, c); err != nil {
		t.Fatal(err)
	}
	if c, err = s.GetConnection(ctx, "acme", ""); err != nil || c.SiteAddress != nil {
		t.Errorf("after a removal: %v %v", c.SiteAddress, err)
	}
	if changed, err := s.SetSiteAddress(ctx, "acme", "", "https://c.test"); changed || err != nil {
		t.Errorf("on a removed connection: %v %v", changed, err)
	}
}
