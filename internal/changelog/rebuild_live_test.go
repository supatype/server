package changelog

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/supatype/server/internal/proxy"
)

// These share live_test.go's Postgres: logical decoding with wal2json, named by SUPATYPE_TEST_LOGICAL_DSN.

// folded records what the listener hands the content rebuild count.
type folded struct {
	mu     sync.Mutex
	txns   []FoldTxn
	failed int
	// failFirst makes the first call fail, as a database that is briefly away would.
	failFirst bool
}

func (f *folded) fold(_ context.Context, txns []FoldTxn) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failFirst && f.failed == 0 {
		f.failed++
		return errors.New("the rebuild tables are not open yet")
	}
	f.txns = append(f.txns, txns...)
	return nil
}

func (f *folded) snapshot() []FoldTxn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]FoldTxn(nil), f.txns...)
}

func (f *folded) waitFor(n int) []FoldTxn {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && len(f.snapshot()) < n {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond)
	return f.snapshot()
}

// rebuildSetup makes a watched table, a draft table that is not, and a listener config with no hooks.
func rebuildSetup(t *testing.T, f *folded) Config {
	dsn := liveDSN(t)
	slotName := "supatype_hooks_test_" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "_"))
	exec(t, dsn,
		`DROP TABLE IF EXISTS public.live_pages, public.live_pages_versions, public.live_other`,
		`CREATE TABLE public.live_pages (id int PRIMARY KEY, title text)`,
		`CREATE TABLE public.live_pages_versions (id int PRIMARY KEY, title text)`,
		`CREATE TABLE public.live_other (id int PRIMARY KEY)`,
		`SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = '`+slotName+`'`,
	)
	t.Cleanup(func() {
		exec(t, dsn, `SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = '`+slotName+`' AND NOT active`)
	})
	watched := map[string]proxy.TableSiteRebuild{"live_pages": {Model: "Page", Sites: proxy.AllSites()}}
	return Config{
		DSN:     dsn,
		Rebuild: func() map[string]proxy.TableSiteRebuild { return watched },
		Fold:    f.fold,
		Poll:    100 * time.Millisecond,
		Slot:    slotName,
	}
}

func TestLiveFoldCountsWatchedChangesPerOperationAndNothingElse(t *testing.T) {
	f := &folded{}
	cfg := rebuildSetup(t, f)
	_, stop := start(t, cfg)
	defer stop()

	exec(t, cfg.DSN,
		`BEGIN`,
		`INSERT INTO public.live_pages VALUES (1, 'a'), (2, 'b')`,
		`UPDATE public.live_pages SET title = 'c' WHERE id = 1`,
		`DELETE FROM public.live_pages WHERE id = 2`,
		`INSERT INTO public.live_other VALUES (1)`,
		`COMMIT`,
	)
	got := f.waitFor(1)
	if len(got) != 1 {
		t.Fatalf("want one transaction folded, got %+v", got)
	}
	if want := (OpCounts{Insert: 2, Update: 1, Delete: 1}); got[0].Tables["live_pages"] != want || len(got[0].Tables) != 1 {
		t.Errorf("counts = %+v, want only live_pages %+v", got[0].Tables, want)
	}
	if got[0].CommitLSN == "" {
		t.Error("the fold needs the commit LSN")
	}
}

func TestLiveFoldIgnoresUnwatchedTablesAndSeedTransactions(t *testing.T) {
	f := &folded{}
	cfg := rebuildSetup(t, f)
	_, stop := start(t, cfg)
	defer stop()

	exec(t, cfg.DSN,
		`INSERT INTO public.live_other VALUES (5)`,
		`BEGIN`,
		`SELECT pg_logical_emit_message(true, 'supatype.hooks', 'skip')`,
		`INSERT INTO public.live_pages VALUES (10, 'seeded')`,
		`COMMIT`,
		`INSERT INTO public.live_pages VALUES (11, 'real')`,
	)
	got := f.waitFor(1)
	if len(got) != 1 || got[0].Tables["live_pages"].Insert != 1 {
		t.Fatalf("want only the real insert counted, got %+v", got)
	}
}

// A draft is written to <table>_versions, which is not watched; publishing writes the live table.
func TestLiveFoldDoesNotCountADraftButCountsThePublish(t *testing.T) {
	f := &folded{}
	cfg := rebuildSetup(t, f)
	_, stop := start(t, cfg)
	defer stop()

	exec(t, cfg.DSN, `INSERT INTO public.live_pages_versions VALUES (1, 'draft')`)
	if got := f.waitFor(0); len(got) != 0 {
		t.Fatalf("a draft was counted: %+v", got)
	}
	exec(t, cfg.DSN, `INSERT INTO public.live_pages VALUES (1, 'published')`)
	if got := f.waitFor(1); len(got) != 1 || got[0].Tables["live_pages"].Insert != 1 {
		t.Fatalf("the publish was not counted once: %+v", got)
	}
}

// A fold that fails holds the slot, so the batch is read again and counted once it succeeds.
func TestLiveAFailedFoldReadsTheBatchAgainAndCountsItOnce(t *testing.T) {
	f := &folded{failFirst: true}
	cfg := rebuildSetup(t, f)
	_, stop := start(t, cfg)
	defer stop()

	exec(t, cfg.DSN, `INSERT INTO public.live_pages VALUES (30, 'x')`)
	got := f.waitFor(1)
	if len(got) != 1 || got[0].Tables["live_pages"].Insert != 1 {
		t.Fatalf("want the insert counted exactly once after the retry, got %+v", got)
	}
	if f.failed != 1 {
		t.Errorf("the first fold should have failed once, failed = %d", f.failed)
	}
}

// A fold that cannot take the batch holds the slot before any hook goes out, so a server whose rebuild
// tables are missing cannot re-send the same after hooks on every poll while WAL piles up.
func TestLiveAFoldThatKeepsFailingNeverResendsTheHooks(t *testing.T) {
	w := newStubWorker(t)
	cfg := liveSetup(t, w)
	watched := map[string]proxy.TableSiteRebuild{"live_posts": {Model: "Post", Sites: proxy.AllSites()}}
	cfg.Rebuild = func() map[string]proxy.TableSiteRebuild { return watched }
	cfg.Fold = func(context.Context, []FoldTxn) error { return errors.New("the rebuild tables are not open yet") }
	_, stop := start(t, cfg)
	defer stop()

	exec(t, cfg.DSN, `INSERT INTO public.live_posts VALUES (1, 'a', 'hidden')`)
	if calls := w.waitFor(t, 1); len(calls) > 1 {
		t.Fatalf("the hook was re-sent %d times while the fold kept failing", len(calls))
	}
}

// Until the rebuild count is ready, its tables alone do not make the listener create a slot.
func TestLiveTheRebuildTablesAloneDoNotWantASlotUntilTheCountIsReady(t *testing.T) {
	f := &folded{}
	cfg := rebuildSetup(t, f)
	var ready atomic.Bool
	cfg.RebuildReady = ready.Load
	l := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	time.Sleep(1500 * time.Millisecond)
	if role := l.Status().Role; role == "reader" || role == "standby" {
		t.Fatalf("the listener took a slot (role %q) before the count was ready", role)
	}
	ready.Store(true)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && l.Status().Role != "reader" {
		time.Sleep(50 * time.Millisecond)
	}
	if l.Status().Role != "reader" {
		t.Fatalf("the listener never read once the count was ready: %+v", l.Status())
	}
}
