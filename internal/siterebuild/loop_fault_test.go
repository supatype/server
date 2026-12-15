package siterebuild

import (
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
)

var faultNow = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

// faultRig is a leader whose database is a faultDB, so the loop's error paths run without Postgres.
type faultRig struct {
	svc    *Service
	db     *faultDB
	sender *fakeSender
	logs   *logtest.Hook
}

func newFaultRig(t *testing.T, m *proxy.RouteManifest, rules ...rule) *faultRig {
	t.Helper()
	hook := logtest.NewGlobal()
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })
	rules = append(rules,
		rule{match: "select folded_through_lsn::text, consecutive", present: true},
		rule{match: "min(sent_at)", present: true},
		rule{match: "folded_through_lsn::text from", present: true},
		rule{match: "min(\"publish_at\")", present: true})
	r := &faultRig{db: newFaulty(rules...), sender: &fakeSender{}, logs: hook}
	r.svc = New(Deps{
		Manifest: func() *proxy.RouteManifest { return m }, Sender: r.sender, Project: "p", Environment: "e",
		Leader: fakeLeader{}, Now: func() time.Time { return faultNow },
	})
	r.svc.Attach(r.db.store())
	return r
}

// warned is whether a warning containing part was logged.
func (r *faultRig) warned(part string) bool {
	for _, e := range r.logs.AllEntries() {
		if e.Level == logrus.WarnLevel && strings.Contains(e.Message, part) {
			return true
		}
	}
	return false
}

// sendingRow finds a row being sent, with its attempts and when the next one is due.
func sendingRow(attempts int, next *time.Time) rule {
	return rule{match: "status = 'sending'", present: true, fill: func(d []any) {
		*d[0].(*string) = "0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77"
		*d[10].(*int) = attempts
		*d[11].(**time.Time) = next
	}}
}

// pendingRow finds a pending row that has been quiet for a long time.
func dueRow() rule {
	return rule{match: "status = 'pending'", present: true, fill: func(d []any) {
		*d[0].(*string) = "0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77"
	}}
}

func TestAStepThatCannotReadItsStateStillCarriesOn(t *testing.T) {
	r := newFaultRig(t, githubManifest(), rule{match: "select folded_through_lsn::text, consecutive", err: errBoom})
	r.svc.Step(ctx)
	if !r.db.saw("set status = 'no_deploy'") {
		t.Error("a failed state read must not stop the rest of the pass")
	}
}

func TestAPausedTriggerResumesWhenThePushChangedTheTarget(t *testing.T) {
	changed := "an older hash"
	paused := rule{match: "select folded_through_lsn::text, consecutive", present: true, fill: func(d []any) {
		at := faultNow
		*d[2].(**time.Time) = &at
		*d[3].(**string) = &changed
	}}
	r := newFaultRig(t, githubManifest(), paused)
	r.svc.Step(ctx)
	if !r.db.saw("paused_at = null") {
		t.Error("a target that changed since the pause must resume it")
	}
	same := r.svc.targetHash()
	r = newFaultRig(t, githubManifest(), rule{match: "select folded_through_lsn::text, consecutive", present: true, fill: func(d []any) {
		at := faultNow
		*d[2].(**time.Time) = &at
		*d[3].(**string) = &same
	}})
	r.svc.Step(ctx)
	if r.db.saw("paused_at = null") {
		t.Error("an unchanged target must stay paused")
	}
	failing := newFaultRig(t, githubManifest(), rule{match: "paused_at = null", err: errBoom}, paused)
	failing.svc.Step(ctx)
	if !failing.warned("could not resume after the target changed") {
		t.Error("a resume that fails must be said")
	}
}

func TestTheTargetHashNamesEnvVariablesNeverTheirValues(t *testing.T) {
	m := githubManifest()
	none := newFaultRig(t, &proxy.RouteManifest{}).svc.targetHash()
	if none == newFaultRig(t, m).svc.targetHash() {
		t.Error("no target and a GitHub target must not hash alike")
	}
	m2 := githubManifest()
	m2.SiteRebuildTarget.Token = &proxy.EnvRef{Env: "OTHER"}
	if newFaultRig(t, m).svc.targetHash() == newFaultRig(t, m2).svc.targetHash() {
		t.Error("renaming the token variable is a changed target")
	}
}

func TestStepSaysWhenItCannotExpireRowsAndStopsWhileARowIsInFlight(t *testing.T) {
	r := newFaultRig(t, githubManifest(), rule{match: "set status = 'no_deploy'", err: errBoom}, sendingRow(1, &faultNow))
	r.svc.Step(ctx)
	if !r.warned("could not expire rebuilds that never deployed") {
		t.Error("an expiry that failed must be said")
	}
	if r.db.saw("status = 'pending'") {
		t.Error("nothing may be decided about the pending row while one is being sent")
	}
}

func visibleManifest() *proxy.RouteManifest {
	m := githubManifest()
	m.SiteRebuild = map[string]proxy.TableSiteRebuild{"posts": {Model: "Post", Sites: proxy.AllSites(), VisibleAt: "publish_at"}}
	return m
}

func dueVisible() rule {
	return rule{match: "min(\"publish_at\")", present: true, fill: func(d []any) {
		at := faultNow.Add(-time.Minute)
		*d[0].(**time.Time) = &at
	}}
}

func TestAFutureVisibleAtThatHasArrivedIsFoldedOnceAndReadAgain(t *testing.T) {
	r := newFaultRig(t, visibleManifest(), dueVisible(), dueRow())
	r.svc.Step(ctx)
	if !r.db.saw("scheduled_hits = scheduled_hits + 1") {
		t.Fatal("a visibleAt that has arrived must be folded as a scheduled hit")
	}
	if r.svc.nextVisible != nil || !r.svc.visibleDirty.Load() {
		t.Error("after folding, the next visibleAt must be read again")
	}
}

func TestAVisibleAtThatCannotBeReadOrRecordedOrFoldedIsSaid(t *testing.T) {
	cases := []struct {
		fail, say string
		with      []rule
	}{
		{"min(\"publish_at\")", "could not read the next time a row becomes visible", nil},
		{"set next_visible_at", "could not record the next time a row becomes visible", nil},
		{"scheduled_hits = scheduled_hits + 1", "could not fold a scheduled rebuild", []rule{dueVisible(), dueRow()}},
	}
	for _, c := range cases {
		rules := append([]rule{{match: c.fail, err: errBoom}}, c.with...)
		r := newFaultRig(t, visibleManifest(), rules...)
		r.svc.Step(ctx)
		if !r.warned(c.say) {
			t.Errorf("%s: want a warning %q, got %v", c.fail, c.say, r.logs.AllEntries())
		}
	}
}

func TestAVisibleAtThatIsStillAheadIsNotFoldedAndNotReadAgainBeforeTheRecheck(t *testing.T) {
	ahead := rule{match: "min(\"publish_at\")", present: true, fill: func(d []any) {
		at := faultNow.Add(time.Hour)
		*d[0].(**time.Time) = &at
	}}
	r := newFaultRig(t, visibleManifest(), ahead)
	r.svc.Step(ctx)
	r.svc.Step(ctx)
	if r.db.saw("scheduled_hits = scheduled_hits + 1") {
		t.Error("a visibleAt in the future must not be folded")
	}
	reads := 0
	for _, sql := range r.db.made {
		if strings.Contains(sql, "min(\"publish_at\")") {
			reads++
		}
	}
	if reads != 1 {
		t.Errorf("the next visibleAt was read %d times in two passes, want once", reads)
	}
}

func TestARowThatCannotBeFoundOrCountedIsNotSent(t *testing.T) {
	r := newFaultRig(t, githubManifest(), rule{match: "status = 'sending'", err: errBoom})
	r.svc.Step(ctx)
	if !r.warned("could not look for a rebuild being sent") || r.db.saw("status = 'pending'") {
		t.Error("a failed look for the sending row must be said and must not let another row fire")
	}
	counting := newFaultRig(t, githubManifest(), rule{match: "set attempts = attempts + 1 where", err: errBoom}, sendingRow(1, nil))
	counting.svc.Step(ctx)
	if !counting.warned("could not count a resend") || len(counting.sender.sent()) != 0 {
		t.Error("a resend that could not be counted must not be sent")
	}
}

func TestARowLeftByADeadProcessIsResentAsTheNextAttempt(t *testing.T) {
	r := newFaultRig(t, githubManifest(), sendingRow(1, nil))
	r.svc.Step(ctx)
	sent := r.sender.sent()
	if len(sent) != 1 || sent[0].Attempt != 2 || sent[0].ID != "0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77" {
		t.Errorf("want the same row sent as attempt 2, got %+v", sent)
	}
}

func TestARetryThatIsNotDueYetWaits(t *testing.T) {
	later := faultNow.Add(time.Minute)
	r := newFaultRig(t, githubManifest(), sendingRow(1, &later))
	r.svc.Step(ctx)
	if len(r.sender.sent()) != 0 {
		t.Error("a retry before its time must not send")
	}
	due := faultNow.Add(-time.Second)
	r = newFaultRig(t, githubManifest(), sendingRow(1, &due))
	r.svc.Step(ctx)
	if len(r.sender.sent()) != 1 {
		t.Error("a retry whose time has come must send")
	}
}

func TestADeliveredAttemptIsRecordedAndOldRowsPrunedAndFailuresAreSaid(t *testing.T) {
	for _, c := range []struct{ fail, say string }{
		{"set status = 'sent'", "could not record how a rebuild went"},
		{"delete from", "could not record how a rebuild went"},
	} {
		r := newFaultRig(t, githubManifest(), rule{match: c.fail, err: errBoom}, sendingRow(1, nil))
		r.svc.Step(ctx)
		if !r.warned(c.say) {
			t.Errorf("%s: want %q", c.fail, c.say)
		}
	}
	ok := newFaultRig(t, githubManifest(), sendingRow(1, nil))
	ok.svc.Step(ctx)
	if !ok.db.saw("set status = 'sent'") || !ok.db.saw("delete from") {
		t.Error("a delivered attempt marks the row sent and then prunes")
	}
}

func TestARetryOutcomeSchedulesTheNextAttemptUntilTheAttemptsAreSpent(t *testing.T) {
	retry := outbound.Result{Outcome: outbound.Retry, Status: 503, Reason: "busy"}
	r := newFaultRig(t, githubManifest(), sendingRow(1, nil))
	r.sender.answer(retry)
	r.svc.Step(ctx)
	if !r.db.saw("next_attempt_at = $2") || r.db.saw("set status = 'failed'") {
		t.Error("the first retryable failure schedules a retry")
	}
	spent := newFaultRig(t, githubManifest(), rule{match: "paused_at = coalesce", present: true}, sendingRow(MaxAttempts-1, nil))
	spent.sender.answer(retry)
	spent.svc.Step(ctx)
	if !spent.db.saw("set status = 'failed'") {
		t.Error("a retryable failure on the last attempt fails the row")
	}
}

func TestAFinalFailureFailsTheRowAndTheFifthPausesTheTrigger(t *testing.T) {
	paused := rule{match: "paused_at = coalesce", present: true, fill: func(d []any) { *d[0].(*bool) = true }}
	r := newFaultRig(t, githubManifest(), paused, sendingRow(1, nil))
	r.sender.answer(outbound.Result{Outcome: outbound.Final, Status: 404, Reason: "no such repo"})
	r.svc.Step(ctx)
	if !r.db.saw("set status = 'failed'") {
		t.Error("a final answer fails the row")
	}
	found := false
	for _, e := range r.logs.AllEntries() {
		found = found || strings.Contains(e.Message, "paused after repeated failures")
	}
	if !found {
		t.Error("the pause must be said")
	}
	broken := newFaultRig(t, githubManifest(), rule{match: "set status = 'failed'", err: errBoom}, sendingRow(1, nil))
	broken.sender.answer(outbound.Result{Outcome: outbound.Final, Status: 404})
	broken.svc.Step(ctx)
	if !broken.warned("could not record how a rebuild went") {
		t.Error("a failure that cannot be recorded must be said")
	}
}

func TestAPendingRowThatIsDueIsSentAsAttemptOne(t *testing.T) {
	r := newFaultRig(t, githubManifest(), dueRow())
	r.svc.Step(ctx)
	sent := r.sender.sent()
	if len(sent) != 1 || sent[0].Attempt != 1 || !r.db.saw("set status = 'sending'") {
		t.Errorf("want one send as attempt 1, got %+v", sent)
	}
	failing := newFaultRig(t, githubManifest(), rule{match: "set status = 'sending'", err: errBoom}, dueRow())
	failing.svc.Step(ctx)
	if !failing.warned("could not start sending a rebuild") || len(failing.sender.sent()) != 0 {
		t.Error("a row that could not be moved to sending must not be sent")
	}
}

func TestAPendingRowOverTheHourlyLimitIsHeldAndNotSent(t *testing.T) {
	m := githubManifest()
	m.Limits = limits(1)
	oldest := faultNow.Add(-10 * time.Minute)
	window := rule{match: "min(sent_at)", present: true, fill: func(d []any) {
		*d[0].(*int) = 1
		*d[1].(**time.Time) = &oldest
	}}
	r := newFaultRig(t, m, window, dueRow())
	r.svc.Step(ctx)
	if !r.db.saw("set held_until") || len(r.sender.sent()) != 0 {
		t.Error("over the limit the row is held, never sent")
	}
}

func TestNothingFiresWithoutATargetOrWhenTheDecisionCannotBeRead(t *testing.T) {
	m := githubManifest()
	m.SiteRebuildTarget = nil
	r := newFaultRig(t, m, dueRow())
	r.svc.Step(ctx)
	if len(r.sender.sent()) != 0 {
		t.Error("no target, no send")
	}
	for _, fail := range []string{"status = 'pending'", "min(sent_at)"} {
		rules := []rule{{match: fail, err: errBoom}, dueRow()}
		if fail == "status = 'pending'" {
			rules = rules[:1]
		}
		bad := newFaultRig(t, githubManifest(), rules...)
		bad.svc.Step(ctx)
		if !bad.warned("could not read what the rebuild decision needs") || len(bad.sender.sent()) != 0 {
			t.Errorf("%s: an unreadable decision must be said and must not send", fail)
		}
	}
}

func TestADecisionThatCannotSeeItsStateOrItsSendingRowDoesNotSend(t *testing.T) {
	// The first read of the sending row belongs to continueSending and finds none; the second is the
	// decision's own.
	cases := map[string]rule{
		"the sending row": {match: "status = 'sending'", nth: 2, err: errBoom},
		"the state":       {match: "select folded_through_lsn::text, consecutive", nth: 2, err: errBoom},
		"the window":      {match: "min(sent_at)", err: errBoom},
	}
	for name, fail := range cases {
		r := newFaultRig(t, githubManifest(), fail, dueRow())
		r.svc.Step(ctx)
		if len(r.sender.sent()) != 0 || !r.warned("could not read what the rebuild decision needs") {
			t.Errorf("%s: an unreadable decision must be said and must not send", name)
		}
	}
}
