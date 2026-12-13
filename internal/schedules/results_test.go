package schedules

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules/spec"
)

func jobByName(t *testing.T, l Listing, name string) JobInfo {
	t.Helper()
	for _, j := range l.Jobs {
		if j.Name == name {
			return j
		}
	}
	t.Fatalf("job %q is not listed: %+v", name, l.Jobs)
	return JobInfo{}
}

func TestTheListSaysWhenAJobIsNextDueBeforeAnyRunAndWhoKeepsTheClock(t *testing.T) {
	r := newRig(t, map[string]spec.Schedule{
		"poll":    {Function: "poll-stock", Every: 60},
		"nightly": {Function: "report", Cron: "0 3 * * *", Timeout: 20000},
	})
	got := r.svc.Listing() // nothing has stepped: this replica has not asked for the leadership
	if got.Leader || got.Off != "" || len(got.Jobs) != 2 {
		t.Fatalf("listing = %+v, want two jobs, not the leader, not off", got)
	}
	poll := jobByName(t, got, "poll")
	if poll.Function != "poll-stock" || poll.Every != 60 || poll.TimeoutMs != spec.DefaultTimeoutMs || poll.Last != nil {
		t.Errorf("poll = %+v", poll)
	}
	if poll.Next == nil || !poll.Next.Equal(at(t, "2026-12-12T10:01:00Z")) {
		t.Errorf("poll next = %v, want 10:01:00", poll.Next)
	}
	nightly := jobByName(t, got, "nightly")
	if nightly.Cron != "0 3 * * *" || nightly.TimeoutMs != 20000 || nightly.Next == nil || !nightly.Next.Equal(at(t, "2026-12-13T03:00:00Z")) {
		t.Errorf("nightly = %+v", nightly)
	}
	r.step()
	if !r.svc.Listing().Leader {
		t.Error("the replica that took the lease is not listed as the leader")
	}
}

func TestALeaderRemembersHowEachRunCameOut(t *testing.T) {
	r := newRig(t, everyMinute)
	r.invoker.during = func() { r.clock.Advance(250 * time.Millisecond) }
	r.invoker.result = Result{Outcome: OutcomeRejected, Status: 403}
	r.step()
	r.clock.Advance(30 * time.Second) // 10:01:00
	r.step()
	last := jobByName(t, r.svc.Listing(), "poll").Last
	want := LastResult{Result: Result{Outcome: OutcomeRejected, Status: 403}, Trigger: TriggerTimer, At: at(t, "2026-12-12T10:01:00Z"), DurationMs: 250}
	if last == nil || *last != want {
		t.Fatalf("last = %+v, want %+v", last, want)
	}
	r.invoker.result = Result{Outcome: OutcomeUnavailable, Reason: "calling the function: refused"}
	r.clock.Advance(time.Minute)
	r.step()
	if last = jobByName(t, r.svc.Listing(), "poll").Last; last.Outcome != OutcomeUnavailable || last.Reason == "" {
		t.Errorf("a later run did not replace the result: %+v", last)
	}
}

func TestAJobSkippedForALongRunLeavesASkippedResult(t *testing.T) {
	r := newRig(t, everyMinute)
	r.invoker.block = make(chan struct{})
	r.step()
	r.clock.Advance(30 * time.Second)
	r.svc.Step(context.Background())
	r.invoker.waitForCalls(t, 1)
	r.clock.Advance(time.Minute)
	r.svc.Step(context.Background()) // due again while the first is going
	last := jobByName(t, r.svc.Listing(), "poll").Last
	if last == nil || last.Outcome != OutcomeSkipped || last.Trigger != TriggerTimer {
		t.Errorf("last = %+v, want a skipped timer run", last)
	}
	close(r.invoker.block)
	r.svc.wg.Wait()
}

func TestLosingAndLeavingTheLeadershipIsReflectedInTheList(t *testing.T) {
	r := newRig(t, everyMinute)
	r.step()
	r.lease.setAlive(false)
	r.leader.set(nil, nil) // nobody grants the lease again
	r.step()
	if r.svc.Listing().Leader {
		t.Error("a replica that lost the lease is still listed as the leader")
	}
	r.leader.set(r.lease, nil)
	r.lease.setAlive(true)
	r.step()
	if !r.svc.Listing().Leader {
		t.Fatal("the replica did not take the lease back")
	}
	r.svc.stop()
	if r.svc.Listing().Leader {
		t.Error("a replica that gave the lease back is still listed as the leader")
	}
}

func TestAServerWithJobsOffListsThemWithoutANextRun(t *testing.T) {
	svc := New(Deps{
		Off:      "no database DSN to elect a leader in",
		Manifest: func() *proxy.RouteManifest { return &proxy.RouteManifest{Schedules: everyMinute} },
	})
	got := svc.Listing()
	if got.Off == "" || len(got.Jobs) != 1 || got.Jobs[0].Next != nil {
		t.Errorf("listing = %+v, want the job with no next run and a reason", got)
	}
	if _, err := svc.RunNow(context.Background(), "poll"); !errors.Is(err, ErrOff) {
		t.Errorf("RunNow err = %v, want ErrOff", err)
	}
}

func TestAJobThatNeverComesDueHasNoNextRunAndAnEmptyManifestListsNothing(t *testing.T) {
	r := newRig(t, map[string]spec.Schedule{"feb": {Function: "f", Cron: "0 0 30 2 *"}, "bad name": {Function: "f", Every: 60}})
	got := r.svc.Listing()
	if len(got.Jobs) != 1 || got.Jobs[0].Name != "feb" || got.Jobs[0].Next != nil {
		t.Errorf("listing = %+v, want only feb, with no next run", got)
	}
	r.manifest = nil
	if got = r.svc.Listing(); got.Jobs == nil || len(got.Jobs) != 0 {
		t.Errorf("listing with no manifest = %+v, want an empty list (not null)", got)
	}
}

func TestRunNowCallsTheFunctionOnAReplicaThatIsNotTheLeaderAndKeepsTheResult(t *testing.T) {
	r := newRig(t, everyMinute)
	r.invoker.during = func() { r.clock.Advance(40 * time.Millisecond) }
	res, err := r.svc.RunNow(context.Background(), "poll") // no Step: this replica never led
	if err != nil {
		t.Fatal(err)
	}
	want := LastResult{Result: Result{Outcome: OutcomeOK}, Trigger: TriggerManual, At: at(t, "2026-12-12T10:00:30Z"), DurationMs: 40}
	if res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	if calls := r.invoker.made(); len(calls) != 1 || calls[0].name != "poll" || !calls[0].due.Equal(want.At) {
		t.Errorf("calls = %+v, want one run of poll due now", calls)
	}
	listing := r.svc.Listing()
	if listing.Leader || jobByName(t, listing, "poll").Last == nil {
		t.Errorf("listing = %+v, want a non-leader that kept the manual result", listing)
	}
}

func TestRunNowRefusesAJobTheManifestDoesNotHold(t *testing.T) {
	r := newRig(t, map[string]spec.Schedule{"poll": {Function: "f", Every: 60}, "BAD": {Function: "f", Every: 60}})
	for _, name := range []string{"missing", "BAD"} {
		if _, err := r.svc.RunNow(context.Background(), name); !errors.Is(err, ErrNoSuchJob) {
			t.Errorf("RunNow(%q) err = %v, want ErrNoSuchJob", name, err)
		}
	}
	if len(r.invoker.made()) != 0 {
		t.Error("a function was called for a job that is not there")
	}
}

func TestRunNowIsSkippedWhileThePreviousRunIsStillGoing(t *testing.T) {
	r := newRig(t, everyMinute)
	r.invoker.block = make(chan struct{})
	done := make(chan LastResult, 1)
	go func() {
		res, _ := r.svc.RunNow(context.Background(), "poll")
		done <- res
	}()
	r.invoker.waitForCalls(t, 1)
	res, err := r.svc.RunNow(context.Background(), "poll")
	if err != nil || res.Outcome != OutcomeSkipped || res.Trigger != TriggerManual {
		t.Fatalf("second RunNow = %+v, %v, want a skipped manual run", res, err)
	}
	close(r.invoker.block)
	if first := <-done; first.Outcome != OutcomeOK {
		t.Errorf("first RunNow = %+v, want ok", first)
	}
	if len(r.invoker.made()) != 1 {
		t.Error("a second call was made over the first")
	}
}

func serve(t *testing.T, svc *Service, method, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec.Code, rec.Body.String()
}

func TestTheAdminListAnswersWithTheListing(t *testing.T) {
	r := newRig(t, everyMinute)
	code, body := serve(t, r.svc, http.MethodGet, "/")
	var got Listing
	if err := json.Unmarshal([]byte(body), &got); err != nil || code != http.StatusOK {
		t.Fatalf("GET / = %d %q (%v)", code, body, err)
	}
	if len(got.Jobs) != 1 || got.Jobs[0].Name != "poll" || got.Jobs[0].Every != 60 {
		t.Errorf("listing = %+v", got)
	}
	if !strings.Contains(body, `"last":null`) {
		t.Errorf("body %q does not say there is no last result", body)
	}
}

func TestTheAdminRunRouteAnswersForEachWayItCanGo(t *testing.T) {
	r := newRig(t, everyMinute)
	code, body := serve(t, r.svc, http.MethodPost, "/poll/run")
	var ran struct {
		Result LastResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &ran); err != nil || code != http.StatusOK || ran.Result.Outcome != OutcomeOK || ran.Result.Trigger != TriggerManual {
		t.Errorf("POST /poll/run = %d %q (%v)", code, body, err)
	}
	if code, _ = serve(t, r.svc, http.MethodPost, "/missing/run"); code != http.StatusNotFound {
		t.Errorf("an unknown job answered %d, want 404", code)
	}
	if code, _ = serve(t, r.svc, http.MethodGet, "/poll/run"); code != http.StatusMethodNotAllowed {
		t.Errorf("GET on the run route answered %d, want 405", code)
	}
	off := New(Deps{Off: "no database DSN to elect a leader in"})
	code, body = serve(t, off, http.MethodPost, "/poll/run")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "no database DSN") {
		t.Errorf("a server with jobs off answered %d %q, want 503 with the reason", code, body)
	}
}
