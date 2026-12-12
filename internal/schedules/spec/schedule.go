// Package spec is the manifest's `schedules` key: timed jobs the server runs by calling a function.
// It imports nothing under internal/, so the manifest, the tenant config and the runner can all use
// it. `supatype push` writes the key from `schedules` in supatype.config.ts and checks the same rules
// before it sends anything; the server checks them again, because a manifest can come from anywhere.
package spec

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// MinEverySeconds is the shortest interval a job may run at. The clock looks once every few seconds,
// and a call is not made for less than a minute of work.
const MinEverySeconds = 60

// MaxEverySeconds is the longest interval, 366 days. It keeps the arithmetic far from overflow, and a
// job that runs less often than yearly is a cron expression.
const MaxEverySeconds = 366 * 24 * 60 * 60

// DefaultTimeoutMs is how long a call may take when the entry names none, in milliseconds. It is the
// edge-function ceiling, so a job that needs longer has to say so, and the worker still holds it to
// its own limit.
const DefaultTimeoutMs = 10_000

// Schedule is one entry of the manifest's `schedules` map: the function to call and when. Exactly one
// of Every (whole seconds, at least MinEverySeconds) and Cron (five fields, UTC) is set.
type Schedule struct {
	// Function is the name of an edge function, as /functions/v1/<name> serves it.
	Function string `json:"function"`
	// Timeout is how long the call may take, in milliseconds. Zero means DefaultTimeoutMs.
	Timeout int    `json:"timeout,omitempty"`
	Every   int64  `json:"every,omitempty"`
	Cron    string `json:"cron,omitempty"`
}

var jobName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// CloneSchedules copies a manifest's schedules map. An empty map clones to nil.
func CloneSchedules(in map[string]Schedule) map[string]Schedule {
	if len(in) == 0 {
		return nil
	}
	return maps.Clone(in)
}

// TimeoutMs is how long the call to this job's function may take, in milliseconds.
func (s Schedule) TimeoutMs() int {
	if s.Timeout <= 0 {
		return DefaultTimeoutMs
	}
	return s.Timeout
}

// Job is one valid schedule with its name, ready to say when it is next due.
type Job struct {
	Name     string
	Schedule Schedule
	cron     *Cron
	// fingerprint is worked out once, when the job is compiled.
	fingerprint string
}

// Compile checks one entry and returns it as a job. The error says which rule it broke, and never
// carries anything but the job's own name and settings.
func Compile(name string, s Schedule) (*Job, error) {
	if !jobName.MatchString(name) {
		return nil, fmt.Errorf("schedule %q: the name must be lowercase letters, digits, - and _, starting with a letter", name)
	}
	if strings.TrimSpace(s.Function) == "" {
		return nil, fmt.Errorf("schedule %q: no function to call", name)
	}
	if s.Timeout < 0 {
		return nil, fmt.Errorf("schedule %q: the timeout is negative", name)
	}
	if (s.Every != 0) == (s.Cron != "") {
		return nil, fmt.Errorf("schedule %q: needs exactly one of every and cron", name)
	}
	if s.Every != 0 {
		if s.Every < MinEverySeconds || s.Every > MaxEverySeconds {
			return nil, fmt.Errorf("schedule %q: every is %d seconds, and it must be from %d to %d", name, s.Every, MinEverySeconds, MaxEverySeconds)
		}
		return newJob(name, s, nil), nil
	}
	cron, err := ParseCron(s.Cron)
	if err != nil {
		return nil, fmt.Errorf("schedule %q: cron %q: %w", name, s.Cron, err)
	}
	return newJob(name, s, cron), nil
}

func newJob(name string, s Schedule, cron *Cron) *Job {
	return &Job{
		Name: name, Schedule: s, cron: cron,
		fingerprint: fmt.Sprintf("%s|%d|%d|%s", s.Function, s.Timeout, s.Every, s.Cron),
	}
}

// Next is the first moment after t this job is due, in UTC, or the zero time when it never is (a cron
// expression for a day that does not exist, such as the 30th of February).
//
// An interval is measured from the Unix epoch, not from when the server started or when a leader took
// over, so a restart or a change of leader neither delays nor repeats a run: "every 6h" is due at 00:00,
// 06:00, 12:00 and 18:00 UTC on every replica. A run missed while nothing was leading is not made up.
func (j *Job) Next(t time.Time) time.Time {
	if j.cron != nil {
		return j.cron.Next(t)
	}
	next := (t.Unix()/j.Schedule.Every + 1) * j.Schedule.Every
	return time.Unix(next, 0).UTC()
}

// Fingerprint changes when the job's schedule or function does, so a clock that follows the manifest
// knows to work out the next run afresh.
func (j *Job) Fingerprint() string { return j.fingerprint }

// Jobs compiles every entry of a manifest's map. A job with an error is left out and reported, so one
// bad entry never stops the others; the order is by name, so the report is stable.
func Jobs(in map[string]Schedule) ([]*Job, []error) {
	var jobs []*Job
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(in)) {
		job, err := Compile(name, in[name])
		if err != nil {
			errs = append(errs, err)
			continue
		}
		jobs = append(jobs, job)
	}
	return jobs, errs
}
