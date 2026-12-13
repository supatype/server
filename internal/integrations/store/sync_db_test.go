package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func copyKey(table string) SyncKey {
	return SyncKey{Integration: "acme", Tenant: "t1", Table: table, Phase: PhaseFirstCopy}
}

func syncStatus(t *testing.T, s *Store, k SyncKey) (status, cursor string, attempts int) {
	t.Helper()
	var cur *string
	err := s.pool.QueryRow(context.Background(),
		`select status, cursor, attempts from integrations.sync_state
		  where integration = $1 and tenant = $2 and source_table = $3 and phase = $4`,
		k.Integration, k.Tenant, k.Table, k.Phase).Scan(&status, &cur, &attempts)
	if err != nil {
		t.Fatal(err)
	}
	if cur != nil {
		cursor = *cur
	}
	return status, cursor, attempts
}

func TestAFirstCopyIsClaimedOneTablePerTenantAndSettledByItsWorker(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	if err := s.EnsureSyncState(ctx, "acme", "t1", []string{"orders", "customers"}); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimSync(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed %+v, %v", claimed, err)
	}
	first := claimed[0].SyncKey
	if again, _ := s.ClaimSync(ctx, 10, time.Minute); len(again) != 0 {
		t.Errorf("a tenant with a copy running had a second claimed: %+v", again)
	}

	if err := s.SaveSyncProgress(ctx, first, "page-2"); err != nil {
		t.Fatal(err)
	}
	if status, cursor, _ := syncStatus(t, s, first); status != SyncRunning || cursor != "page-2" {
		t.Errorf("after progress: %s %q", status, cursor)
	}
	if err := s.DeferSync(ctx, first, time.Now().Add(-time.Hour), 2, "rate limited"); err != nil {
		t.Fatal(err)
	}
	claimed, err = s.ClaimSync(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].SyncKey != first || claimed[0].Cursor != "page-2" || claimed[0].Attempts != 2 {
		t.Fatalf("the deferred copy resumes where it stopped: %+v, %v", claimed, err)
	}
	if err := s.FinishSync(ctx, first); err != nil {
		t.Fatal(err)
	}
	if status, cursor, attempts := syncStatus(t, s, first); status != SyncIdle || cursor != "" || attempts != 0 {
		t.Errorf("after finishing: %s %q %d", status, cursor, attempts)
	}

	claimed, err = s.ClaimSync(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].SyncKey == first {
		t.Fatalf("the other table is next: %+v, %v", claimed, err)
	}
	second := claimed[0].SyncKey
	if err := s.FailSync(ctx, second, "access denied"); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := syncStatus(t, s, second); status != SyncFailed {
		t.Errorf("status = %s", status)
	}
}

func TestFailedCopiesAreRetriedForOneTenantOrForAll(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	for _, tenant := range []string{"t1", "t2"} {
		if err := s.EnsureSyncState(ctx, "acme", tenant, []string{"orders"}); err != nil {
			t.Fatal(err)
		}
	}
	claimed, err := s.ClaimSync(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claimed %+v, %v", claimed, err)
	}
	for _, row := range claimed {
		if err := s.FailSync(ctx, row.SyncKey, "stopped"); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.RetryFailedCopies(ctx, "acme", "t1"); err != nil || n != 1 {
		t.Errorf("one tenant moved %d, %v", n, err)
	}
	if n, err := s.RetryFailedCopies(ctx, "acme", ""); err != nil || n != 1 {
		t.Errorf("the rest moved %d, %v", n, err)
	}
	if n, err := s.RetryFailedCopies(ctx, "acme", ""); err != nil || n != 0 {
		t.Errorf("nothing failed, yet %d moved, %v", n, err)
	}
}

func TestPeriodicPhasesFollowAFinishedFirstCopy(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	if err := s.EnsureSyncState(ctx, "acme", "t1", []string{"orders"}); err != nil {
		t.Fatal(err)
	}
	copyRows, _ := s.ClaimSync(ctx, 10, time.Minute)
	if len(copyRows) != 1 {
		t.Fatalf("claimed %+v", copyRows)
	}
	// Nothing follows a copy that has not finished.
	past := time.Now().Add(-time.Hour)
	if err := s.ScheduleFollowUp(ctx, "acme", "orders", PhaseChanges, past, ""); err != nil {
		t.Fatal(err)
	}
	if rows, _ := s.ClaimPhases(ctx, PeriodicPhases, 10, time.Minute); len(rows) != 0 {
		t.Fatalf("a follow-up appeared before the copy finished: %+v", rows)
	}
	if err := s.FinishSync(ctx, copyRows[0].SyncKey); err != nil {
		t.Fatal(err)
	}
	for _, phase := range PeriodicPhases {
		if err := s.ScheduleFollowUp(ctx, "acme", "orders", phase, past, "start"); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := s.ClaimPhases(ctx, []string{PhaseChanges}, 10, time.Minute)
	if err != nil || len(rows) != 1 || rows[0].Phase != PhaseChanges || rows[0].Cursor != "start" {
		t.Fatalf("claimed %+v, %v", rows, err)
	}
	changes := rows[0].SyncKey
	if err := s.TouchSync(ctx, changes); err != nil {
		t.Fatal(err)
	}
	if err := s.CompletePhase(ctx, changes, time.Now().Add(24*time.Hour), "high-water"); err != nil {
		t.Fatal(err)
	}
	if status, cursor, _ := syncStatus(t, s, changes); status != SyncDue || cursor != "high-water" {
		t.Errorf("after the run: %s %q", status, cursor)
	}
	if _, err := s.StartSweep(ctx, changes); err == nil {
		t.Error("a sweep started on a row that is not running")
	}
}

func TestASweepRemembersWhatItSawAndForgetsWhenDone(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	if err := s.EnsureSyncState(ctx, "acme", "t1", []string{"orders"}); err != nil {
		t.Fatal(err)
	}
	rows, _ := s.ClaimSync(ctx, 10, time.Minute)
	if err := s.FinishSync(ctx, rows[0].SyncKey); err != nil {
		t.Fatal(err)
	}
	if err := s.ScheduleFollowUp(ctx, "acme", "orders", PhaseSweep, time.Now().Add(-time.Hour), ""); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ClaimPhases(ctx, []string{PhaseSweep}, 10, time.Minute)
	if err != nil || len(rows) != 1 {
		t.Fatalf("claimed %+v, %v", rows, err)
	}

	runID, err := s.StartSweep(ctx, rows[0].SyncKey)
	if err != nil || runID == "" {
		t.Fatalf("start: %q, %v", runID, err)
	}
	if err := s.AddSweepSeen(ctx, runID, []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	unseen, err := s.SweepUnseen(ctx, runID, []string{"a", "b", "c"})
	if err != nil || len(unseen) != 1 || unseen[0] != "c" {
		t.Errorf("unseen = %v, %v", unseen, err)
	}

	// A restart of the same sweep drops what the cut-short run saw and starts a new run.
	next, err := s.StartSweep(ctx, rows[0].SyncKey)
	if err != nil || next == runID {
		t.Fatalf("restart: %q, %v", next, err)
	}
	if unseen, _ := s.SweepUnseen(ctx, runID, []string{"a"}); len(unseen) != 1 {
		t.Errorf("the old run still remembers: %v", unseen)
	}
	if err := s.AddSweepSeen(ctx, next, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearSweepSeen(ctx, next); err != nil {
		t.Fatal(err)
	}
	if unseen, _ := s.SweepUnseen(ctx, next, []string{"a"}); len(unseen) != 1 {
		t.Errorf("a cleared run still remembers: %v", unseen)
	}
}

func TestEverySyncCallReportsAPoolThatIsGone(t *testing.T) {
	s := closedStore(t)
	ctx := context.Background()
	k := copyKey("orders")
	var errs = map[string]error{
		"ensure":    s.EnsureSyncState(ctx, "acme", "t1", []string{"orders"}),
		"progress":  s.SaveSyncProgress(ctx, k, "c"),
		"finish":    s.FinishSync(ctx, k),
		"defer":     s.DeferSync(ctx, k, time.Now(), 1, "x"),
		"fail":      s.FailSync(ctx, k, "x"),
		"follow up": s.ScheduleFollowUp(ctx, "acme", "orders", PhaseChanges, time.Now(), ""),
		"complete":  s.CompletePhase(ctx, k, time.Now(), ""),
		"touch":     s.TouchSync(ctx, k),
		"add seen":  s.AddSweepSeen(ctx, "00000000-0000-0000-0000-000000000000", []string{"a"}),
		"clear":     s.ClearSweepSeen(ctx, "00000000-0000-0000-0000-000000000000"),
	}
	_, errs["claim"] = s.ClaimSync(ctx, 1, time.Minute)
	_, errs["claim phases"] = s.ClaimPhases(ctx, PeriodicPhases, 1, time.Minute)
	_, errs["retry failed"] = s.RetryFailedCopies(ctx, "acme", "")
	_, errs["start sweep"] = s.StartSweep(ctx, k)
	_, errs["unseen"] = s.SweepUnseen(ctx, "00000000-0000-0000-0000-000000000000", []string{"a"})
	_, errs["claim events"] = s.ClaimEvents(ctx, 1, time.Minute)
	errs["complete event"] = s.CompleteEvent(ctx, 1)
	_, errs["replay"] = s.ReplayEvents(ctx, ReplayFilter{IDs: []int64{1}})
	_, errs["purge"] = s.PurgeEvents(ctx, time.Now(), time.Now(), 10)
	for name, err := range errs {
		if err == nil {
			t.Errorf("%s on a closed pool succeeded", name)
		}
	}
}

func TestAnUnstartedSweepIsNamedInItsError(t *testing.T) {
	s := migratedStore(t)
	_, err := s.StartSweep(context.Background(), SyncKey{Integration: "acme", Tenant: "t1", Table: "orders", Phase: PhaseSweep})
	if !errors.Is(err, errSweepNotRunning) {
		t.Errorf("got %v", err)
	}
}
