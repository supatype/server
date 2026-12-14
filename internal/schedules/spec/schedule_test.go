package spec

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCompileAcceptsAnIntervalAndACronExpression(t *testing.T) {
	every, err := Compile("poll", Schedule{Function: "poll-stock", Every: 900})
	if err != nil || every.Name != "poll" || every.Schedule.Function != "poll-stock" {
		t.Fatalf("an interval: %+v, %v", every, err)
	}
	cron, err := Compile("nightly", Schedule{Function: "report", Cron: "0 3 * * *"})
	if err != nil || cron.Name != "nightly" {
		t.Fatalf("a cron expression: %+v, %v", cron, err)
	}
}

func TestCompileRefusesWhatPushRefuses(t *testing.T) {
	for _, c := range []struct {
		name  string
		s     Schedule
		match string
	}{
		{"Nightly", Schedule{Function: "f", Every: 900}, "the name must be"},
		{"1poll", Schedule{Function: "f", Every: 900}, "the name must be"},
		{"", Schedule{Function: "f", Every: 900}, "the name must be"},
		{"poll", Schedule{Function: "  ", Every: 900}, "no function to call"},
		{"poll", Schedule{Every: 900}, "no function to call"},
		{"poll", Schedule{Function: "f", Every: 900, Timeout: -1}, "the timeout is negative"},
		{"poll", Schedule{Function: "f"}, "exactly one of every and cron"},
		{"poll", Schedule{Function: "f", Every: 900, Cron: "* * * * *"}, "exactly one of every and cron"},
		{"poll", Schedule{Function: "f", Every: 59}, "from 60 to"},
		{"poll", Schedule{Function: "f", Every: -60}, "from 60 to"},
		{"poll", Schedule{Function: "f", Every: MaxEverySeconds + 1}, "from 60 to"},
		{"poll", Schedule{Function: "f", Cron: "0 3 * *"}, "4 fields"},
	} {
		job, err := Compile(c.name, c.s)
		if err == nil || job != nil || !strings.Contains(err.Error(), c.match) {
			t.Errorf("Compile(%q, %+v) = %v, %v; want an error containing %q", c.name, c.s, job, err, c.match)
		}
	}
}

func TestCompileAcceptsTheLimitsOfEvery(t *testing.T) {
	for _, every := range []int64{MinEverySeconds, MaxEverySeconds} {
		if _, err := Compile("poll", Schedule{Function: "f", Every: every}); err != nil {
			t.Errorf("every %d: %v", every, err)
		}
	}
}

// An interval is measured from the Unix epoch, so every replica agrees on when it is due.
func TestAnIntervalIsDueOnTheEpochGridAndNeverAtTheMomentItIsAskedAbout(t *testing.T) {
	hourly, _ := Compile("poll", Schedule{Function: "f", Every: 3600})
	if got, want := hourly.Next(at(t, "2026-12-12T10:30:00Z")), at(t, "2026-12-12T11:00:00Z"); !got.Equal(want) {
		t.Errorf("hourly after 10:30: got %s, want %s", got, want)
	}
	quarter, _ := Compile("poll", Schedule{Function: "f", Every: 900})
	if got, want := quarter.Next(at(t, "2026-12-12T10:15:00Z")), at(t, "2026-12-12T10:30:00Z"); !got.Equal(want) {
		t.Errorf("every 15 minutes after 10:15: got %s, want %s", got, want)
	}
	if got := quarter.Next(at(t, "2026-12-12T10:15:00Z")); got.Location().String() != "UTC" {
		t.Errorf("the next run is in %s, want UTC", got.Location())
	}
	daily, _ := Compile("poll", Schedule{Function: "f", Every: 86400})
	if got, want := daily.Next(at(t, "2026-12-12T10:30:00Z")), at(t, "2026-12-13T00:00:00Z"); !got.Equal(want) {
		t.Errorf("daily after 10:30: got %s, want %s", got, want)
	}
}

func TestACronJobAsksItsExpression(t *testing.T) {
	job, _ := Compile("nightly", Schedule{Function: "f", Cron: "0 3 * * *"})
	if got, want := job.Next(at(t, "2026-12-12T10:00:00Z")), at(t, "2026-12-13T03:00:00Z"); !got.Equal(want) {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestTheCallTimeoutIsTheEntrysOwnOrTheDefault(t *testing.T) {
	if got := (Schedule{}).TimeoutMs(); got != DefaultTimeoutMs {
		t.Errorf("no timeout: got %d, want %d", got, DefaultTimeoutMs)
	}
	if got := (Schedule{Timeout: 4000}).TimeoutMs(); got != 4000 {
		t.Errorf("a timeout of 4000: got %d", got)
	}
}

func TestTheFingerprintChangesWithAnythingThatMovesARun(t *testing.T) {
	base := Schedule{Function: "f", Timeout: 1000, Every: 900}
	job := func(s Schedule) string {
		j, err := Compile("poll", s)
		if err != nil {
			t.Fatal(err)
		}
		return j.Fingerprint()
	}
	seen := map[string]bool{job(base): true}
	for _, changed := range []Schedule{
		{Function: "g", Timeout: 1000, Every: 900},
		{Function: "f", Timeout: 2000, Every: 900},
		{Function: "f", Timeout: 1000, Every: 1800},
		{Function: "f", Timeout: 1000, Cron: "0 3 * * *"},
	} {
		fp := job(changed)
		if seen[fp] {
			t.Errorf("%+v has the fingerprint of another schedule: %q", changed, fp)
		}
		seen[fp] = true
	}
	first, second := job(base), job(base)
	if first != second {
		t.Error("the same schedule has two fingerprints")
	}
}

func TestCloneSchedulesIsIndependentAndNilWhenEmpty(t *testing.T) {
	if CloneSchedules(nil) != nil || CloneSchedules(map[string]Schedule{}) != nil {
		t.Error("an empty map should clone to nil")
	}
	in := map[string]Schedule{"poll": {Function: "f", Every: 900}}
	out := CloneSchedules(in)
	out["poll"] = Schedule{Function: "changed"}
	delete(out, "other")
	if in["poll"].Function != "f" {
		t.Error("a change to the clone reached the original")
	}
}

func TestJobsLeavesOutABadEntryAndKeepsTheRestByName(t *testing.T) {
	jobs, errs := Jobs(map[string]Schedule{
		"zeta":  {Function: "f", Every: 900},
		"alpha": {Function: "f", Cron: "0 3 * * *"},
		"bad":   {Function: "f"},
	})
	if len(jobs) != 2 || jobs[0].Name != "alpha" || jobs[1].Name != "zeta" {
		t.Errorf("jobs = %+v", jobs)
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), `"bad"`) {
		t.Errorf("errs = %v", errs)
	}
}

func TestAScheduleReadsFromTheManifestJSON(t *testing.T) {
	var got map[string]Schedule
	raw := `{"poll":{"function":"poll-stock","timeout":4000,"every":900},"nightly":{"function":"report","timeout":10000,"cron":"0 3 * * *"}}`
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got["poll"] != (Schedule{Function: "poll-stock", Timeout: 4000, Every: 900}) ||
		got["nightly"] != (Schedule{Function: "report", Timeout: 10000, Cron: "0 3 * * *"}) {
		t.Errorf("got %+v", got)
	}
}
