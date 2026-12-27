package changelog

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A slot Postgres has invalidated, and a lagging one it has not. Same database as live_test.go. These
// change max_slot_wal_keep_size on the whole server and put it back afterwards.

// limitSlotWAL makes Postgres invalidate any slot more than 1MB behind at its next checkpoint.
func limitSlotWAL(t *testing.T, dsn string) {
	t.Helper()
	t.Cleanup(func() {
		exec(t, dsn, `ALTER SYSTEM RESET max_slot_wal_keep_size`, `SELECT pg_reload_conf()`)
	})
	exec(t, dsn, `ALTER SYSTEM SET max_slot_wal_keep_size = '1MB'`, `SELECT pg_reload_conf()`)
	time.Sleep(500 * time.Millisecond)
}

// writeWAL moves the server several segments on.
func writeWAL(t *testing.T, dsn string) {
	t.Helper()
	for range 3 {
		exec(t, dsn, `SELECT pg_logical_emit_message(false, 'supatype.test', 'x')`, `SELECT pg_switch_wal()`)
	}
}

func walStatus(t *testing.T, dsn, name string) string {
	t.Helper()
	var status string
	err := connect(t, dsn).QueryRow(context.Background(),
		`SELECT wal_status FROM pg_replication_slots WHERE slot_name = $1`, name).Scan(&status)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func invalidateSlot(t *testing.T, dsn, name string) {
	t.Helper()
	limitSlotWAL(t, dsn)
	writeWAL(t, dsn)
	exec(t, dsn, `CHECKPOINT`)
	if got := walStatus(t, dsn, name); got != "lost" {
		t.Fatalf("the slot should be invalidated, wal_status is %q", got)
	}
}

// waitForNotice polls until the listener reports that it replaced an invalidated slot.
func waitForNotice(t *testing.T, l *Listener) Status {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if st := l.Status(); st.Role == "reader" && strings.Contains(st.LastError, "invalidated (wal_removed)") {
			return st
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the listener never reported replacing the invalidated slot: %+v", l.Status())
	return Status{}
}

// wantOnlyRow checks that a change made after the recovery is delivered, and the lost one is not.
func wantOnlyRow(t *testing.T, w *stubWorker, l *Listener, dsn, id string) {
	t.Helper()
	exec(t, dsn, `INSERT INTO public.live_posts VALUES (`+id+`, 'after', 'x')`)
	calls := w.waitFor(t, 1)
	if len(calls) != 1 || string(calls[0].Body.Rows[0]["id"]) != id {
		t.Fatalf("want only row %s delivered, got %+v with status %+v", id, calls, l.Status())
	}
}

func TestLiveReplacesASlotInvalidatedBeforeItConnects(t *testing.T) {
	w := newStubWorker(t)
	cfg := liveSetup(t, w)
	if err := (slot{conn: connect(t, cfg.DSN), name: cfg.Slot}).ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	exec(t, cfg.DSN, `INSERT INTO public.live_posts VALUES (90, 'lost', 'x')`)
	invalidateSlot(t, cfg.DSN, cfg.Slot)

	l, stop := start(t, cfg)
	defer stop()

	if st := waitForNotice(t, l); st.Path != PathChangeLog {
		t.Fatalf("want the change-log path, got %+v", st)
	}
	wantOnlyRow(t, w, l, cfg.DSN, "91")
}

func TestLiveReplacesASlotInvalidatedWhileReading(t *testing.T) {
	w := newStubWorker(t)
	cfg := liveSetup(t, w)
	l, stop := start(t, cfg)
	defer stop()

	// Holding the schema push lock pauses reads, so the slot falls behind with the session still up.
	push := connect(t, cfg.DSN)
	if _, err := push.Exec(context.Background(), `SELECT pg_advisory_lock($1, $2)`, pushLockClass, pushLockID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	exec(t, cfg.DSN, `INSERT INTO public.live_posts VALUES (92, 'lost', 'x')`)
	invalidateSlot(t, cfg.DSN, cfg.Slot)
	if err := push.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	waitForNotice(t, l)
	wantOnlyRow(t, w, l, cfg.DSN, "93")
}

// An unreserved slot is as far behind as a slot can be and still be read.
func TestLiveKeepsALaggingSlotThatIsStillReadable(t *testing.T) {
	w := newStubWorker(t)
	cfg := liveSetup(t, w)
	if err := (slot{conn: connect(t, cfg.DSN), name: cfg.Slot}).ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	exec(t, cfg.DSN, `INSERT INTO public.live_posts VALUES (94, 'behind', 'x')`)
	limitSlotWAL(t, cfg.DSN)
	writeWAL(t, cfg.DSN)
	if got := walStatus(t, cfg.DSN, cfg.Slot); got != "unreserved" {
		t.Fatalf("the slot should be lagging but readable, wal_status is %q", got)
	}

	l, stop := start(t, cfg)
	defer stop()
	calls := w.waitFor(t, 1)
	if len(calls) != 1 || string(calls[0].Body.Rows[0]["id"]) != "94" {
		t.Fatalf("the change made before the listener started must be delivered: %+v", calls)
	}
	if st := l.Status(); st.LastError != "" {
		t.Fatalf("nothing was lost, so nothing to report: %+v", st)
	}
}
