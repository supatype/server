package store

import (
	"context"
	"testing"
	"time"
)

func eventState(t *testing.T, s *Store, eventID string) string {
	t.Helper()
	var state string
	err := s.pool.QueryRow(context.Background(),
		`select state from integrations.events where event_id = $1`, eventID).Scan(&state)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func insertEvents(t *testing.T, s *Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		ok, err := s.InsertEvent(context.Background(), NewEvent{
			Integration: "acme", EventID: id, Topic: "orders/created", Tenant: "t1",
			Headers: map[string]string{"id": id}, Body: []byte(`{"n":1}`),
		})
		if err != nil || !ok {
			t.Fatalf("insert %s: stored=%v err=%v", id, ok, err)
		}
	}
}

func TestADeliveryIsStoredOnceWhateverTheSenderRetries(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	insertEvents(t, s, "e1")
	ok, err := s.InsertEvent(ctx, NewEvent{Integration: "acme", EventID: "e1", Topic: "orders/created", Body: []byte(`{}`)})
	if err != nil || ok {
		t.Errorf("a repeated delivery: stored=%v err=%v", ok, err)
	}
	// A delivery with no headers stores an empty object rather than null.
	ok, err = s.InsertEvent(ctx, NewEvent{Integration: "acme", EventID: "e2", Topic: "orders/created", Body: []byte(`{}`)})
	if err != nil || !ok {
		t.Fatalf("no headers: stored=%v err=%v", ok, err)
	}
	var headers string
	if err := s.pool.QueryRow(ctx, `select headers::text from integrations.events where event_id = 'e2'`).Scan(&headers); err != nil {
		t.Fatal(err)
	}
	if headers != "{}" {
		t.Errorf("headers = %s", headers)
	}
}

func TestAnEventMovesThroughClaimRetryDeathAndReplay(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	insertEvents(t, s, "done", "retry", "dead", "held")

	claimed, err := s.ClaimEvents(ctx, 10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, ev := range claimed {
		ids[ev.EventID] = ev.ID
		if ev.Attempts != 1 || ev.Headers["id"] != ev.EventID || len(ev.Body) == 0 {
			t.Errorf("claimed %+v", ev)
		}
	}
	if len(ids) != 4 {
		t.Fatalf("claimed %d events, want 4", len(ids))
	}
	if again, _ := s.ClaimEvents(ctx, 10, time.Minute); len(again) != 0 {
		t.Errorf("an event within its lease was claimed twice: %d", len(again))
	}

	if err := s.CompleteEvent(ctx, ids["done"]); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryEvent(ctx, ids["retry"], time.Now().Add(-time.Second), "timeout"); err != nil {
		t.Fatal(err)
	}
	if err := s.KillEvent(ctx, ids["dead"], "bad payload"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"done": EventDone, "retry": EventFailed, "dead": EventDead, "held": EventProcessing} {
		if got := eventState(t, s, id); got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}

	// The failed event is due again and is the only one claimed.
	if again, err := s.ClaimEvents(ctx, 10, time.Minute); err != nil || len(again) != 1 || again[0].Attempts != 2 {
		t.Errorf("reclaim = %+v, %v", again, err)
	}

	// An event being processed is left alone; a finished one goes back to pending.
	moved, err := s.ReplayEvents(ctx, ReplayFilter{IDs: []int64{ids["held"], ids["done"]}})
	if err != nil || moved != 1 {
		t.Errorf("replay by id moved %d, %v", moved, err)
	}
	moved, err = s.ReplayEvents(ctx, ReplayFilter{Integration: "acme", State: EventDead})
	if err != nil || moved != 1 {
		t.Errorf("replay by state moved %d, %v", moved, err)
	}
	if got := eventState(t, s, "dead"); got != EventPending {
		t.Errorf("a replayed dead event is %s", got)
	}
}

func TestOnlyOldFinishedEventsArePurged(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	insertEvents(t, s, "old-done", "old-dead", "new-done", "pending")
	claimed, err := s.ClaimEvents(ctx, 3, time.Minute)
	if err != nil || len(claimed) != 3 {
		t.Fatalf("claimed %d, %v", len(claimed), err)
	}
	for _, ev := range claimed {
		switch ev.EventID {
		case "old-dead":
			err = s.KillEvent(ctx, ev.ID, "gone")
		default:
			err = s.CompleteEvent(ctx, ev.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	sqlExec(t, s, `update integrations.events set processed_at = now() - interval '3 days' where event_id like 'old-%'`)

	cut := time.Now().Add(-24 * time.Hour)
	purged, err := s.PurgeEvents(ctx, cut, cut, 1)
	if err != nil || purged != 2 {
		t.Fatalf("purged %d, %v", purged, err)
	}
	var left int
	if err := s.pool.QueryRow(ctx, `select count(*) from integrations.events`).Scan(&left); err != nil || left != 2 {
		t.Errorf("%d events left, %v", left, err)
	}
}

func TestOnlyOneReplicaIsTheLeaderAtATime(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	var inner bool
	ran, err := s.WithLeader(ctx, func(ctx context.Context) error {
		var err error
		inner, err = s.WithLeader(ctx, func(context.Context) error { return nil })
		return err
	})
	if err != nil || !ran {
		t.Fatalf("outer: ran=%v err=%v", ran, err)
	}
	if inner {
		t.Error("a second replica became leader while the first held the lock")
	}
	ran, err = s.WithLeader(ctx, func(context.Context) error { return nil })
	if err != nil || !ran {
		t.Errorf("the lock was not released: ran=%v err=%v", ran, err)
	}
}
