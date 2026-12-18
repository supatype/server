package schedules

import (
	"context"
	"maps"
	"time"

	"github.com/supatype/server/internal/schedules/spec"
)

// OutcomeSkipped is a run that was not made because the job's previous run was still going.
const OutcomeSkipped = "skipped"

// What started a run.
const (
	TriggerTimer  = "timer"
	TriggerManual = "manual"
)

// LastResult is how a job's most recent run came out. It never carries what the function answered.
type LastResult struct {
	Result
	Trigger    string    `json:"trigger"`
	At         time.Time `json:"at"`
	DurationMs int64     `json:"durationMs"`
}

// record keeps a job's latest result, replacing the one before.
func (s *Service) record(name string, res LastResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[name] = res
}

// lastResult is a job's latest result, or nil when this process has seen none.
func (s *Service) lastResult(name string) *LastResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, ok := s.results[name]
	if !ok {
		return nil
	}
	return &res
}

// JobInfo is one job as the admin list shows it. The schedule is given as the manifest states it
// (Every in seconds, or Cron in UTC); wording it for people is the reader's job.
type JobInfo struct {
	Name      string      `json:"name"`
	Function  string      `json:"function"`
	Every     int64       `json:"everySeconds,omitempty"`
	Cron      string      `json:"cron,omitempty"`
	TimeoutMs int         `json:"timeoutMs"`
	Next      *time.Time  `json:"next"`
	Last      *LastResult `json:"last"`
}

// Listing is the admin list. Only the leader keeps the clock and runs the timer, so Leader says
// whether this replica is it: when it is not, Last holds only the runs made by a Run now sent to
// this replica, and the leader's own results are not visible from here. Next is the same on every
// replica, because it is worked out from the manifest and the clock alone. Off, when set, is why
// no job runs on this server, and Next is then empty.
type Listing struct {
	Leader bool      `json:"leader"`
	Off    string    `json:"off,omitempty"`
	Jobs   []JobInfo `json:"jobs"`
}

// Listing reports the manifest's jobs with each one's next run and last result.
func (s *Service) Listing() Listing {
	now := s.deps.Now()
	out := Listing{Leader: s.leading.Load(), Off: s.deps.Off, Jobs: []JobInfo{}}
	// Not currentJobs: that reports a bad entry through state the clock's goroutine owns.
	jobs, _ := s.compiledJobs()
	ctx := context.Background()
	for _, job := range jobs {
		out.Jobs = append(out.Jobs, s.info(ctx, job, now))
	}
	return out
}

// schedulesNow is the manifest's schedules map as served right now, or nil.
func (s *Service) schedulesNow() map[string]spec.Schedule {
	m := s.deps.Manifest()
	if m == nil {
		return nil
	}
	return m.Schedules
}

// compiledJobs is what spec.Jobs made of the schedules map the last time it differed from the one
// before. The map is kept as a copy, so an edit to the manifest's own map is seen as a change.
type compiledJobs struct {
	made bool
	from map[string]spec.Schedule
	jobs []*spec.Job
	errs []error
}

// compiledJobs compiles the manifest's schedules, and does it again only when they changed since the
// last call, so the clock's tick and the admin list do not parse every cron expression each time. The
// jobs are read-only to the caller.
func (s *Service) compiledJobs() ([]*spec.Job, []error) {
	now := s.schedulesNow()
	s.compiledMu.Lock()
	defer s.compiledMu.Unlock()
	if !s.compiled.made || !maps.Equal(s.compiled.from, now) {
		jobs, errs := spec.Jobs(now)
		s.compiled = compiledJobs{made: true, from: maps.Clone(now), jobs: jobs, errs: errs}
	}
	return s.compiled.jobs, s.compiled.errs
}

// info describes one job. The stored latest run wins over this process's memory so a restart or a
// different replica still shows it.
func (s *Service) info(ctx context.Context, job *spec.Job, now time.Time) JobInfo {
	info := JobInfo{
		Name:      job.Name,
		Function:  job.Schedule.Function,
		Every:     job.Schedule.Every,
		Cron:      job.Schedule.Cron,
		TimeoutMs: job.Schedule.TimeoutMs(),
		Last:      s.lastFor(ctx, job.Name),
	}
	if next := job.Next(now); s.deps.Off == "" && !next.IsZero() {
		info.Next = &next
	}
	return info
}

// lastFor prefers the stored latest run, falling back to the in-memory result when no store is
// open or the read fails.
func (s *Service) lastFor(ctx context.Context, name string) *LastResult {
	if st := s.runStore(); st != nil {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		last, err := st.LastRun(readCtx, name)
		if err == nil && last != nil {
			return last
		}
		if err != nil {
			s.log.WithError(err).Warn("timed jobs: could not read the last run from history")
		}
	}
	return s.lastResult(name)
}
