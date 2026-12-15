package siterebuild

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/proxy"
)

var ctx = context.Background()

func TestEveryStoreCallGivesBackTheErrorOfItsStatement(t *testing.T) {
	now := time.Now()
	watched := map[string]proxy.TableSiteRebuild{"posts": {Model: "Post", VisibleAt: "publish_at"}}
	calls := []struct {
		name string
		fail string
		call func(s *Store) error
	}{
		{"Pending", "status = 'pending'", func(s *Store) error { _, err := s.Pending(ctx); return err }},
		{"Sending", "status = 'sending'", func(s *Store) error { _, err := s.Sending(ctx); return err }},
		{"Get", "id = $1::uuid", func(s *Store) error { _, err := s.Get(ctx, "x"); return err }},
		{"List", "order by created_at", func(s *Store) error { _, err := s.List(ctx, 5); return err }},
		{"SentWindow", "count(*), min(sent_at)", func(s *Store) error { _, _, err := s.SentWindow(ctx, now); return err }},
		{"Hold", "set held_until", func(s *Store) error { return s.Hold(ctx, "x", now) }},
		{"StartSending", "set status = 'sending'", func(s *Store) error { return s.StartSending(ctx, "x") }},
		{"CountResend", "set attempts = attempts + 1 where", func(s *Store) error { return s.CountResend(ctx, "x") }},
		{"RecordRetry", "next_attempt_at = $2", func(s *Store) error { return s.RecordRetry(ctx, "x", now, 500, "no") }},
		{"ExpireNoDeploy", "set status = 'no_deploy'", func(s *Store) error { return s.ExpireNoDeploy(ctx, now) }},
		{"Prune", "delete from", func(s *Store) error { return s.Prune(ctx) }},
		{"LoadState", "select folded_through_lsn::text, consecutive", func(s *Store) error { _, err := s.LoadState(ctx); return err }},
		{"LoadState creating the row", "insert into integrations.site_rebuild_state", func(s *Store) error { _, err := s.LoadState(ctx); return err }},
		{"ClearPaused", "paused_at = null", func(s *Store) error { return s.ClearPaused(ctx) }},
		{"ClearPaused creating the row", "insert into integrations.site_rebuild_state", func(s *Store) error { return s.ClearPaused(ctx) }},
		{"SetNextVisible", "set next_visible_at", func(s *Store) error { return s.SetNextVisible(ctx, &now) }},
		{"SetNextVisible creating the row", "insert into integrations.site_rebuild_state", func(s *Store) error { return s.SetNextVisible(ctx, nil) }},
		{"NextVisible", "min(\"publish_at\")", func(s *Store) error { _, err := s.NextVisible(ctx, "public", watched); return err }},
	}
	for _, c := range calls {
		db := newFaulty(rule{match: c.fail, err: errBoom})
		if err := c.call(db.store()); !errors.Is(err, errBoom) {
			t.Errorf("%s: want the statement's error, got %v", c.name, err)
		}
	}
}

func TestAListedRowThatCannotBeReadFailsTheList(t *testing.T) {
	db := newFaulty(rule{match: "order by created_at", rows: 2, scanErr: errBoom})
	if _, err := db.store().List(ctx, 5); !errors.Is(err, errBoom) {
		t.Errorf("a row that cannot be scanned must fail the list, got %v", err)
	}
	empty := newFaulty()
	rows, err := empty.store().List(ctx, 5)
	if err != nil || rows == nil || len(rows) != 0 {
		t.Errorf("no rows is an empty list, not nil: %v %v", rows, err)
	}
}

func TestGetSaysNotFoundForNoRowAndLeavesOtherErrorsAlone(t *testing.T) {
	if _, err := newFaulty().store().Get(ctx, "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("no row is ErrNotFound, got %v", err)
	}
	row, err := newFaulty(rule{match: "id = $1::uuid", present: true}).store().Get(ctx, "x")
	if err != nil || row == nil || row.Changes == nil {
		t.Errorf("a found row is read with an empty change map, got %+v %v", row, err)
	}
}

func TestATransactionThatCannotBeginOrCommitIsAnError(t *testing.T) {
	begin := newFaulty()
	begin.begin = errBoom
	if err := begin.store().RecordSent(ctx, "x", 200, time.Now()); !errors.Is(err, errBoom) {
		t.Errorf("begin: %v", err)
	}
	commit := newFaulty()
	commit.commit = errBoom
	if err := commit.store().RecordSent(ctx, "x", 200, time.Now()); !errors.Is(err, errBoom) {
		t.Errorf("commit: %v", err)
	}
}

func TestAStatementThatFailsInsideATransactionRollsItBackAndStopsThere(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name, fail, never string
		call              func(s *Store) error
	}{
		{"RecordSent marking sent", "set status = 'sent'", "'superseded'", func(s *Store) error { return s.RecordSent(ctx, "x", 200, now) }},
		{"RecordSent superseding", "set status = 'superseded'", "consecutive_failures = 0", func(s *Store) error { return s.RecordSent(ctx, "x", 200, now) }},
		{"RecordSent clearing failures", "consecutive_failures = 0", "", func(s *Store) error { return s.RecordSent(ctx, "x", 200, now) }},
		{"RecordFailed marking failed", "set status = 'failed'", "consecutive_failures + 1", func(s *Store) error { _, err := s.RecordFailed(ctx, "x", 500, "no", "h", now); return err }},
		{"RecordFailed counting", "consecutive_failures + 1", "paused_at = coalesce", func(s *Store) error { _, err := s.RecordFailed(ctx, "x", 500, "no", "h", now); return err }},
		{"RecordFailed pausing", "paused_at = coalesce", "", func(s *Store) error { _, err := s.RecordFailed(ctx, "x", 500, "no", "h", now); return err }},
		{"FoldScheduled opening", "insert into integrations.site_rebuilds", "scheduled_hits", func(s *Store) error { return s.FoldScheduled(ctx, now) }},
		{"FoldScheduled counting", "scheduled_hits", "", func(s *Store) error { return s.FoldScheduled(ctx, now) }},
	}
	for _, c := range cases {
		db := newFaulty(rule{match: c.fail, err: errBoom}, rule{match: "status = 'pending' for update", present: true})
		if err := c.call(db.store()); !errors.Is(err, errBoom) {
			t.Errorf("%s: want the statement's error, got %v", c.name, err)
		}
		if db.rollback != 1 {
			t.Errorf("%s: the transaction was rolled back %d times, want once", c.name, db.rollback)
		}
		if c.never != "" && db.saw(c.never) {
			t.Errorf("%s: went on to %q after the failure", c.name, c.never)
		}
	}
}

func TestRecordFailedReportsWhetherThatPausedTheTrigger(t *testing.T) {
	paused := newFaulty(rule{match: "paused_at = coalesce", present: true, fill: func(d []any) { *d[0].(*bool) = true }})
	got, err := paused.store().RecordFailed(ctx, "x", 500, "no", "h", time.Now())
	if err != nil || !got {
		t.Errorf("the fifth failure pauses: %v %v", got, err)
	}
	got, err = newFaulty(rule{match: "paused_at = coalesce", present: true}).store().RecordFailed(ctx, "x", 500, "no", "h", time.Now())
	if err != nil || got {
		t.Errorf("an earlier failure does not pause: %v %v", got, err)
	}
}

func TestMarkDeployedKeepsAFirstVersionAndRefusesAnUnsentRow(t *testing.T) {
	status := func(s string) rule {
		return rule{match: "id = $1::uuid", present: true, fill: func(d []any) { *d[1].(*string) = s }}
	}
	deployed := newFaulty(status(StatusDeployed))
	if row, err := deployed.store().MarkDeployed(ctx, "x", "v2", time.Now()); err != nil || row.Status != StatusDeployed || deployed.saw("update") {
		t.Errorf("a deployed row keeps its first version and is not updated: %+v %v", row, err)
	}
	for _, s := range []string{StatusPending, StatusSending, StatusFailed} {
		if _, err := newFaulty(status(s)).store().MarkDeployed(ctx, "x", "v", time.Now()); !errors.Is(err, ErrNotSent) {
			t.Errorf("%s: want ErrNotSent, got %v", s, err)
		}
	}
	if _, err := newFaulty().store().MarkDeployed(ctx, "x", "v", time.Now()); !errors.Is(err, ErrNotFound) {
		t.Errorf("no row: want ErrNotFound, got %v", err)
	}
	failing := newFaulty(rule{match: "set status = 'deployed'", err: errBoom}, status(StatusSent))
	if _, err := failing.store().MarkDeployed(ctx, "x", "v", time.Now()); !errors.Is(err, errBoom) {
		t.Errorf("the update's error must come back, got %v", err)
	}
}

func TestLoadStateReadsTheStatesTimesInUTC(t *testing.T) {
	zone := time.FixedZone("x", 3600)
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, zone)
	lsn, target := "0/10", "h"
	db := newFaulty(rule{match: "select folded_through_lsn::text, consecutive", present: true, fill: func(d []any) {
		*d[0].(**string) = &lsn
		*d[2].(**time.Time) = &at
		*d[3].(**string) = &target
		*d[4].(**time.Time) = &at
	}})
	st, err := db.store().LoadState(ctx)
	if err != nil || st.FoldedThroughLSN != lsn || st.PausedAt.Location() != time.UTC || st.NextVisibleAt.Location() != time.UTC {
		t.Errorf("state %+v %v", st, err)
	}
}

func TestSentWindowReportsTheOldestSendInUTC(t *testing.T) {
	zone := time.FixedZone("x", 3600)
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, zone)
	db := newFaulty(rule{match: "min(sent_at)", present: true, fill: func(d []any) {
		*d[0].(*int) = 3
		*d[1].(**time.Time) = &at
	}})
	n, oldest, err := db.store().SentWindow(ctx, time.Now())
	if err != nil || n != 3 || oldest.Location() != time.UTC || !oldest.Equal(at) {
		t.Errorf("window %d %v %v", n, oldest, err)
	}
}

func TestFoldStopsAtTheFirstStatementThatFails(t *testing.T) {
	txn := []changelog.FoldTxn{{CommitLSN: "0/20", Tables: posts(1)}}
	watched := map[string]proxy.TableSiteRebuild{"posts": {Model: "Post", Sites: proxy.AllSites()}}
	pending := rule{match: "status = 'pending' for update", present: true}
	locked := rule{match: "folded_through_lsn::text from", present: true}
	cases := []struct{ name, fail, never string }{
		{"the state row", "insert into integrations.site_rebuild_state", "for update"},
		{"the lock", "folded_through_lsn::text from", "insert into integrations.site_rebuilds"},
		{"opening the pending row", "insert into integrations.site_rebuilds", "set changes"},
		{"the counts", "set changes", "set folded_through_lsn"},
		{"the fold position", "set folded_through_lsn", ""},
	}
	for _, c := range cases {
		db := newFaulty(rule{match: c.fail, err: errBoom}, pending, locked)
		touched, err := db.store().Fold(ctx, txn, watched, time.Now())
		if !errors.Is(err, errBoom) {
			t.Errorf("%s: want the statement's error, got %v", c.name, err)
		}
		if c.never != "" && db.saw(c.never) {
			t.Errorf("%s: went on to %q", c.name, c.never)
		}
		_ = touched
	}
}

func TestFoldRefusesABatchWithAnUnreadableLSNAndReadsAStoredOne(t *testing.T) {
	bad := []changelog.FoldTxn{{CommitLSN: "nonsense", Tables: posts(1)}}
	if _, err := newFaulty().store().Fold(ctx, bad, nil, time.Now()); err == nil {
		t.Error("an LSN that cannot be read must fail the fold, not be counted as zero")
	}
	stored := "zz"
	corrupt := newFaulty(rule{match: "folded_through_lsn::text from", present: true, fill: func(d []any) { *d[0].(**string) = &stored }})
	if _, err := corrupt.store().Fold(ctx, bad, nil, time.Now()); err == nil {
		t.Error("a stored position that cannot be read must fail the fold")
	}
}

func TestOpeningThePendingRowGivesUpAfterTwoTriesAndSaysNotFound(t *testing.T) {
	db := newFaulty()
	err := db.store().FoldScheduled(ctx, time.Now())
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("a row that never shows after two inserts is ErrNotFound, got %v", err)
	}
	inserts := 0
	for _, sql := range db.made {
		if sql != "" && len(sql) > 6 && sql[:6] == "insert" {
			inserts++
		}
	}
	if inserts != 2 {
		t.Errorf("tried %d inserts, want 2", inserts)
	}
}

func TestOpenPendingReadErrorsComeBack(t *testing.T) {
	db := newFaulty(rule{match: "status = 'pending' for update", err: errBoom})
	if err := db.store().FoldScheduled(ctx, time.Now()); !errors.Is(err, errBoom) {
		t.Errorf("want the read's error, got %v", err)
	}
	var _ pgx.Row = fakeRow{}
}

func TestRequestManualStopsAtTheFirstStatementThatFails(t *testing.T) {
	pending := rule{match: "status = 'pending' for update", present: true}
	for _, fail := range []string{"insert into integrations.site_rebuilds", "set manual = true", "paused_at = null"} {
		db := newFaulty(rule{match: fail, err: errBoom}, pending)
		if row, err := db.store().RequestManual(ctx, "u", time.Now()); !errors.Is(err, errBoom) || row != nil {
			t.Errorf("%s: want the statement's error and no row, got %v %v", fail, row, err)
		}
	}
	ok := newFaulty(pending, rule{match: "id = $1::uuid", present: true})
	if row, err := ok.store().RequestManual(ctx, "u", time.Now()); err != nil || row == nil {
		t.Errorf("manual request: %v %v", row, err)
	}
}
