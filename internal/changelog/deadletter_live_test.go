package changelog

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

// The dead-letter table against a real Postgres, named by SUPATYPE_TEST_LOGICAL_DSN as for the
// other live tests. The table is made by running the migration itself, so the SQL under test is
// the SQL that ships. Skipped without a DSN.

const deadLetterMigration = "../../migrations/20261212120000_add_hook_dead_letters.up.sql"

func liveDeadLetters(t *testing.T) (*PGStore, context.Context) {
	t.Helper()
	dsn := liveDSN(t)
	raw, err := os.ReadFile(deadLetterMigration)
	if err != nil {
		t.Fatal(err)
	}
	migration := strings.ReplaceAll(string(raw), `{{ index .Options "Namespace" }}`, "auth")
	exec(t, dsn, `create schema if not exists auth`, `drop table if exists auth.hook_dead_letters`, migration)
	conn := connect(t, dsn)
	t.Cleanup(func() { exec(t, dsn, `drop table if exists auth.hook_dead_letters`) })
	return NewPGStore(conn), context.Background()
}

func TestLiveDeadLettersSaveListReplayDiscard(t *testing.T) {
	store, ctx := liveDeadLetters(t)
	for _, id := range []string{"0/1:public.orders:insert", "0/2:public.orders:update", "0/3:public.items:insert"} {
		fn := "on-order"
		if strings.HasSuffix(id, "items:insert") {
			fn = "on-item"
		}
		if err := store.Save(ctx, newDeadLetter(sampleDelivery(fn, id), 5, "hook answered 500")); err != nil {
			t.Fatal(err)
		}
	}

	page, err := store.List(ctx, ListFilter{Limit: 2}.Bounded())
	if err != nil || len(page) != 2 || page[0].ID >= page[1].ID {
		t.Fatalf("a page is bounded and oldest first: %+v, %v", page, err)
	}
	rest, err := store.List(ctx, ListFilter{After: page[1].ID}.Bounded())
	if err != nil || len(rest) != 1 || rest[0].DeliveryID != "0/3:public.items:insert" {
		t.Fatalf("the next page continues after the last id: %+v, %v", rest, err)
	}
	if page[0].Payload != nil {
		t.Fatal("a listing must not carry payloads")
	}
	byFn, err := store.List(ctx, ListFilter{Function: "on-item"}.Bounded())
	if err != nil || len(byFn) != 1 {
		t.Fatalf("filter by function: %+v, %v", byFn, err)
	}
}

func TestLiveDeadLetterAgainAddsToTheSameRow(t *testing.T) {
	store, ctx := liveDeadLetters(t)
	d := newDeadLetter(sampleDelivery("fn", "0/1:public.orders:insert"), 5, "first")
	for _, reason := range []string{"first", "second"} {
		d.LastError = reason
		if err := store.Save(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.Select(ctx, Selector{Function: "fn"}, 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("want one row, got %+v, %v", got, err)
	}
	if got[0].Attempts != 10 || got[0].LastError != "second" {
		t.Fatalf("attempts add up and the latest error wins: %+v", got[0])
	}
	payload, err := store.Payload(ctx, got[0].ID)
	if err != nil || string(payload) == "" {
		t.Fatalf("the payload is read on its own: %s, %v", payload, err)
	}
	if _, err := store.Payload(ctx, got[0].ID+100); !errors.Is(err, ErrDeadLetterGone) {
		t.Fatalf("a missing dead letter has no payload: %v", err)
	}
}

func TestLiveReplayRemovesAndFailureCounts(t *testing.T) {
	store, ctx := liveDeadLetters(t)
	for _, id := range []string{"a", "b"} {
		if err := store.Save(ctx, newDeadLetter(sampleDelivery("fn", id), 5, "down")); err != nil {
			t.Fatal(err)
		}
	}
	resolve := func(f string) (string, error) { return f, nil }
	failing := NewDeadLetters(store, downCaller("fn"), resolve, nil)
	if _, err := failing.Replay(ctx, Selector{IDs: []int64{1}}); err != nil {
		t.Fatal(err)
	}
	left, err := store.Select(ctx, Selector{Function: "fn"}, 10)
	if err != nil || len(left) != 2 || left[0].Attempts != 5 || left[1].Attempts != 6 {
		t.Fatalf("a failed replay keeps the row, counts the attempt and goes behind the rest: %+v, %v", left, err)
	}
	working := NewDeadLetters(store, &recordingCaller{}, resolve, nil)
	if _, err := working.Replay(ctx, Selector{Function: "fn"}); err != nil {
		t.Fatal(err)
	}
	if left, _ := store.Select(ctx, Selector{Function: "fn"}, 10); len(left) != 0 {
		t.Fatalf("answered replays are removed: %+v", left)
	}
}

func TestLiveDiscardAndEmptySelector(t *testing.T) {
	store, ctx := liveDeadLetters(t)
	if err := store.Save(ctx, newDeadLetter(sampleDelivery("fn", "a"), 5, "down")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Delete(ctx, Selector{}); err == nil {
		t.Fatal("an empty selector must not delete everything")
	}
	if n, err := store.Delete(ctx, Selector{Function: "fn"}); err != nil || n != 1 {
		t.Fatalf("discarded %d, %v", n, err)
	}
}

func TestLiveLettersThatCannotSucceedDoNotHoldTheRestBack(t *testing.T) {
	store, ctx := liveDeadLetters(t)
	for _, id := range []string{"dropped", "failing", "good"} {
		d := newDeadLetter(sampleDelivery("fn", id), 5, "down")
		if id == "dropped" {
			d.Payload, d.PayloadDropped = nil, true
		}
		if err := store.Save(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RecordFailure(ctx, 2, "still down"); err != nil {
		t.Fatal(err)
	}
	got, err := store.Select(ctx, Selector{Function: "fn"}, 10)
	if err != nil || len(got) != 3 {
		t.Fatalf("%+v, %v", got, err)
	}
	if got[0].DeliveryID != "good" || got[1].DeliveryID != "failing" || got[2].DeliveryID != "dropped" {
		t.Fatalf("order: %s, %s, %s", got[0].DeliveryID, got[1].DeliveryID, got[2].DeliveryID)
	}
}

func TestLiveALostConnectionIsAnErrorFromEveryOperation(t *testing.T) {
	dsn := liveDSN(t)
	conn := connect(t, dsn)
	_ = conn.Close(context.Background())
	store, ctx := NewPGStore(conn), context.Background()
	for name, run := range map[string]func() error{
		"save":           func() error { return store.Save(ctx, newDeadLetter(sampleDelivery("fn", "a"), 5, "down")) },
		"list":           func() error { _, err := store.List(ctx, ListFilter{}.Bounded()); return err },
		"select":         func() error { _, err := store.Select(ctx, Selector{Function: "fn"}, 1); return err },
		"payload":        func() error { _, err := store.Payload(ctx, 1); return err },
		"record failure": func() error { return store.RecordFailure(ctx, 1, "down") },
		"delete":         func() error { _, err := store.Delete(ctx, Selector{Function: "fn"}); return err },
	} {
		if run() == nil {
			t.Errorf("%s reported success on a closed connection", name)
		}
	}
	_, err := pgRenderer{conn: conn}.render(ctx, "public", "posts", []map[string]json.RawMessage{{"id": json.RawMessage("1")}})
	if !errors.Is(err, errSessionLost) {
		t.Errorf("rendering on a closed connection: %v, want the lost session", err)
	}
}
