package siterebuild

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/outbound"
)

func TestFoldCountsAReReadBatchOnce(t *testing.T) {
	r := newRig(t)
	lsn := r.fold(posts(3))
	r.foldAt(lsn, posts(3))
	r.foldAt("0/1", posts(9))
	row := r.row(`status = 'pending'`)
	if got := row.Changes["Post"]; got.Insert != 3 {
		t.Errorf("the same transaction, read again, was counted %d times", got.Insert)
	}
	state, _ := r.store.LoadState(context.Background())
	if state.FoldedThroughLSN != lsn {
		t.Errorf("folded through %q, want %q", state.FoldedThroughLSN, lsn)
	}
}

func TestFoldGathersBatchesIntoOnePendingRowKeyedByModelName(t *testing.T) {
	r := newRig(t)
	r.fold(posts(2))
	r.advance(10 * time.Second)
	r.fold(map[string]changelog.OpCounts{"posts": {Update: 1}, "authors": {Delete: 4}})
	if n := r.rows(StatusPending); n != 1 {
		t.Fatalf("%d pending rows, want one", n)
	}
	row := r.row(`status = 'pending'`)
	want := map[string]changelog.OpCounts{"Post": {Insert: 2, Update: 1}, "Author": {Delete: 4}}
	if got, _ := json.Marshal(row.Changes); string(got) == "" || row.Changes["Post"] != want["Post"] || row.Changes["Author"] != want["Author"] {
		t.Errorf("changes = %+v, want %+v", row.Changes, want)
	}
	if !row.LastChangeAt.Equal(r.now) || !row.FirstChangeAt.Equal(r.now.Add(-10*time.Second)) {
		t.Errorf("first %v last %v", row.FirstChangeAt, row.LastChangeAt)
	}
	if row.Reason != ReasonChanges || !row.Sites.All {
		t.Errorf("reason %q sites %+v", row.Reason, row.Sites)
	}
}

func TestATableTheManifestNoLongerWatchesIsNotCounted(t *testing.T) {
	r := newRig(t)
	r.fold(map[string]changelog.OpCounts{"comments": {Insert: 1}})
	if n := r.rows(StatusPending); n != 0 {
		t.Errorf("an unwatched table opened %d rows", n)
	}
}

func TestAQuietRowIsSentOnceWithTheContractBody(t *testing.T) {
	r := newRig(t)
	r.fold(posts(3))
	r.advance(29 * time.Second)
	r.step()
	if len(r.sender.sent()) != 0 {
		t.Fatal("sent before 30 seconds of quiet")
	}
	r.advance(time.Second)
	r.step()
	r.step()
	sent := r.sender.sent()
	if len(sent) != 1 || sent[0].Attempt != 1 {
		t.Fatalf("deliveries = %+v", sent)
	}
	var body Payload
	if err := json.Unmarshal(sent[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if body.RebuildID != sent[0].ID || body.Project != "abcd1234" || body.Environment != "production" || body.Changes["Post"].Insert != 3 || body.Reason != "changes" {
		t.Errorf("body = %+v", body)
	}
	row := r.row(`id = $1::uuid`, sent[0].ID)
	if row.Status != StatusSent || row.SentAt == nil || row.TargetStatus == nil || *row.TargetStatus != 204 {
		t.Errorf("row = %+v", row)
	}
}

func TestNonstopEditingFiresAtTheFiveMinuteCap(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 12; i++ {
		r.fold(posts(1))
		r.step()
		r.advance(29 * time.Second)
	}
	if len(r.sender.sent()) != 1 {
		t.Errorf("deliveries = %d, want exactly one at the cap", len(r.sender.sent()))
	}
}

func TestOnlyOneRowIsInFlightAndASecondWaitsForIt(t *testing.T) {
	r := newRig(t)
	r.sender.answer(outbound.Result{Outcome: outbound.Retry, Status: 503, Reason: "busy"})
	r.fold(posts(1))
	r.advance(Quiet)
	r.step()
	// A manual request is due at once, so only the row in flight can be holding it back.
	if _, err := r.store.RequestManual(context.Background(), "cli", r.now); err != nil {
		t.Fatal(err)
	}
	r.advance(10 * time.Second)
	r.step()
	if got := len(r.sender.sent()); got != 1 {
		t.Fatalf("a second row was sent while the first was retrying: %d deliveries", got)
	}
	if r.rows(StatusSending) != 1 || r.rows(StatusPending) != 1 {
		t.Errorf("sending %d pending %d", r.rows(StatusSending), r.rows(StatusPending))
	}
}

func TestRetriesKeepTheIDAndFailAfterFourAttempts(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 4; i++ {
		r.sender.answer(outbound.Result{Outcome: outbound.Retry, Status: 500, Reason: "boom"})
	}
	r.fold(posts(1))
	r.advance(Quiet)
	r.step()
	for _, wait := range []time.Duration{30 * time.Second, 90 * time.Second, 8 * time.Minute} {
		r.advance(wait - time.Second)
		r.step()
		before := len(r.sender.sent())
		r.advance(time.Second)
		r.step()
		if len(r.sender.sent()) != before+1 {
			t.Fatalf("no retry after %v", wait)
		}
	}
	sent := r.sender.sent()
	if len(sent) != 4 {
		t.Fatalf("%d attempts, want four", len(sent))
	}
	for i, d := range sent {
		if d.ID != sent[0].ID || d.Attempt != i+1 {
			t.Errorf("attempt %d: id %q attempt %d", i, d.ID, d.Attempt)
		}
	}
	row := r.row(`id = $1::uuid`, sent[0].ID)
	if row.Status != StatusFailed || row.Error == nil || *row.Error != "boom" || row.TargetStatus == nil || *row.TargetStatus != 500 {
		t.Errorf("row = %+v", row)
	}
}

func TestAFinalAnswerFailsAtOnceWithoutARetry(t *testing.T) {
	r := newRig(t)
	r.sender.answer(outbound.Result{Outcome: outbound.Final, Status: 400, Reason: "bad"})
	r.fold(posts(1))
	r.advance(Quiet)
	r.step()
	r.advance(time.Hour)
	r.step()
	if len(r.sender.sent()) != 1 || r.rows(StatusFailed) != 1 {
		t.Errorf("deliveries %d failed %d", len(r.sender.sent()), r.rows(StatusFailed))
	}
}

func TestANewSendSupersedesAnOlderOneThatNeverDeployed(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 2; i++ {
		r.fold(posts(1))
		r.advance(Quiet)
		r.step()
	}
	if r.rows(StatusSent) != 1 || r.rows(StatusSuperseded) != 1 {
		t.Errorf("sent %d superseded %d", r.rows(StatusSent), r.rows(StatusSuperseded))
	}
}

func TestFiveFailuresInARowPauseAndChangesStillFold(t *testing.T) {
	r := newRig(t)
	for i := 0; i < PauseAfter; i++ {
		r.sender.answer(outbound.Result{Outcome: outbound.Final, Status: 404, Reason: "gone"})
		r.fold(posts(1))
		r.advance(Quiet)
		r.step()
	}
	state, _ := r.store.LoadState(context.Background())
	if state.PausedAt == nil {
		t.Fatal("not paused after five failures")
	}
	r.fold(posts(7))
	r.advance(time.Hour)
	r.step()
	if len(r.sender.sent()) != PauseAfter {
		t.Errorf("sent while paused: %d", len(r.sender.sent()))
	}
	if got := r.row(`status = 'pending'`).Changes["Post"].Insert; got != 7 {
		t.Errorf("a change made while paused was not folded: %d", got)
	}
	if err := r.store.ClearPaused(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.step()
	if len(r.sender.sent()) != PauseAfter+1 {
		t.Error("resume did not let the held row go")
	}
}

func TestAManualRequestFiresAtOnceAndClearsThePause(t *testing.T) {
	r := newRig(t)
	if _, err := r.pool.Exec(context.Background(), `insert into integrations.site_rebuild_state (id, paused_at, consecutive_failures) values (true, now(), 5)`); err != nil {
		t.Fatal(err)
	}
	row, err := r.store.RequestManual(context.Background(), "user-7", r.now)
	if err != nil {
		t.Fatal(err)
	}
	if row.Reason != ReasonManual || row.RequestedBy == nil || *row.RequestedBy != "user-7" {
		t.Errorf("row = %+v", row)
	}
	r.step()
	if len(r.sender.sent()) != 1 {
		t.Errorf("a manual request waited for quiet")
	}
}

func TestARestartResendsTheRowThatWasBeingSentWithTheSameID(t *testing.T) {
	r := newRig(t)
	r.fold(posts(1))
	pending := r.row(`status = 'pending'`)
	if err := r.store.StartSending(context.Background(), pending.ID); err != nil {
		t.Fatal(err)
	}
	r.svc = r.newService()
	r.step()
	r.step()
	sent := r.sender.sent()
	if len(sent) != 1 || sent[0].ID != pending.ID || sent[0].Attempt != 2 {
		t.Fatalf("deliveries = %+v", sent)
	}
}

func TestTheHourlyLimitHoldsARowAndNeverDropsIt(t *testing.T) {
	r := newRig(t)
	r.manifest.Limits = limits(1)
	r.fold(posts(1))
	r.advance(Quiet)
	r.step()
	sentAt := r.now
	r.fold(posts(2))
	r.advance(Quiet)
	r.step()
	if len(r.sender.sent()) != 1 {
		t.Fatal("sent over the limit")
	}
	held := r.row(`status = 'pending'`)
	if held.HeldUntil == nil || !held.HeldUntil.Equal(sentAt.Add(time.Hour)) {
		t.Errorf("held until %v, want %v", held.HeldUntil, sentAt.Add(time.Hour))
	}
	r.fold(posts(3))
	if got := r.row(`status = 'pending'`).Changes["Post"].Insert; got != 5 {
		t.Errorf("changes made while held were not folded in: %d", got)
	}
	r.advance(time.Hour)
	r.step()
	if len(r.sender.sent()) != 2 {
		t.Error("the held row never went out")
	}
}

func TestWithoutATargetNothingIsSent(t *testing.T) {
	r := newRig(t)
	r.manifest.SiteRebuildTarget = nil
	r.fold(posts(1))
	r.advance(time.Hour)
	r.step()
	if len(r.sender.sent()) != 0 || r.rows(StatusPending) != 1 {
		t.Errorf("deliveries %d pending %d", len(r.sender.sent()), r.rows(StatusPending))
	}
}

func TestASentRowWithNoDeployBecomesNoDeployAndADeploymentStillMarksIt(t *testing.T) {
	r := newRig(t)
	r.fold(posts(1))
	r.advance(Quiet)
	r.step()
	id := r.sender.sent()[0].ID
	r.advance(NoDeployAfter + time.Second)
	r.step()
	if r.row(`id = $1::uuid`, id).Status != StatusNoDeploy {
		t.Fatal("not expired")
	}
	row, err := r.store.MarkDeployed(context.Background(), id, "v12", r.now)
	if err != nil || row.Status != StatusDeployed || *row.DeploymentVersion != "v12" || row.DeployedAt == nil {
		t.Fatalf("row %+v err %v", row, err)
	}
	again, err := r.store.MarkDeployed(context.Background(), id, "v12", r.now)
	if err != nil || again.Status != StatusDeployed {
		t.Errorf("not idempotent: %+v %v", again, err)
	}
}

func TestADeploymentCannotBeMarkedOnARowThatWasNeverSent(t *testing.T) {
	r := newRig(t)
	r.fold(posts(1))
	id := r.row(`status = 'pending'`).ID
	if _, err := r.store.MarkDeployed(context.Background(), id, "v1", r.now); err != ErrNotSent {
		t.Errorf("err = %v, want ErrNotSent", err)
	}
	if _, err := r.store.MarkDeployed(context.Background(), "0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77", "v1", r.now); err != ErrNotFound {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestOnlyTheNewestTwoHundredRowsAreKept(t *testing.T) {
	r := newRig(t)
	if _, err := r.pool.Exec(context.Background(), `insert into integrations.site_rebuilds (status, reason, created_at)
		select 'sent', 'changes', now() - make_interval(secs => g) from generate_series(1, 230) g`); err != nil {
		t.Fatal(err)
	}
	if err := r.store.Prune(context.Background()); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = r.pool.QueryRow(context.Background(), `select count(*) from integrations.site_rebuilds`).Scan(&n)
	if n != KeepRows {
		t.Errorf("%d rows kept, want %d", n, KeepRows)
	}
}

func (r *rig) pauseOnTarget() {
	r.t.Helper()
	for i := 0; i < PauseAfter; i++ {
		r.sender.answer(outbound.Result{Outcome: outbound.Final, Status: 404, Reason: "gone"})
		r.fold(posts(1))
		r.advance(Quiet)
		r.step()
	}
	state, _ := r.store.LoadState(context.Background())
	if state.PausedAt == nil || state.PausedTarget == nil {
		r.t.Fatalf("not paused against a target: %+v", state)
	}
}

// A push that changes the target resumes the trigger, and the comparison is against what the database
// says the trigger paused on, so it holds after a restart and on another replica.
func TestAChangedTargetResumesAPausedTriggerAfterARestart(t *testing.T) {
	r := newRig(t)
	r.pauseOnTarget()
	r.svc = r.newService() // a restart: nothing in memory
	r.manifest.SiteRebuildTarget.Repo = "acme/other-site"
	r.step()
	state, _ := r.store.LoadState(context.Background())
	if state.PausedAt != nil || state.PausedTarget != nil || state.ConsecutiveFailures != 0 {
		t.Errorf("still paused after the target changed: %+v", state)
	}
}

func TestAnUnchangedTargetStaysPausedAcrossARestart(t *testing.T) {
	r := newRig(t)
	r.pauseOnTarget()
	r.svc = r.newService()
	r.step()
	if state, _ := r.store.LoadState(context.Background()); state.PausedAt == nil {
		t.Error("resumed with the same target")
	}
}

func TestChangingASecretNameCountsAsAChangedTarget(t *testing.T) {
	r := newRig(t)
	r.pauseOnTarget()
	r.manifest.SiteRebuildTarget.Token.Env = "OTHER_TOKEN"
	r.step()
	if state, _ := r.store.LoadState(context.Background()); state.PausedAt != nil {
		t.Error("a new secret name did not resume")
	}
}
