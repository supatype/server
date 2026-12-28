package schedules

import (
	"context"
	"time"
)

// RunRecord is one stored job run as the history API returns it. FinishedAt is nil while a run is
// still going. Error carries the invoker's reason, never what the function sent or answered.
type RunRecord struct {
	ID         int64      `json:"id"`
	JobName    string     `json:"jobName"`
	Trigger    string     `json:"trigger"`
	Status     string     `json:"status"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	DurationMs int64      `json:"durationMs"`
	HTTPStatus *int       `json:"httpStatus,omitempty"`
	Error      string     `json:"error,omitempty"`
	// Detail is a queue handler run's message ids and counts.
	Detail *RunDetail `json:"detail,omitempty"`
}

// RunStore keeps job run history. Production uses Postgres; tests may use an in-memory store.
type RunStore interface {
	StartRun(ctx context.Context, jobName, trigger string, at time.Time) (int64, error)
	FinishRun(ctx context.Context, id int64, at time.Time, res Result, durationMs int64) error
	RecordSkipped(ctx context.Context, jobName, trigger string, at time.Time, reason string) error
	LastRun(ctx context.Context, jobName string) (*LastResult, error)
	Runs(ctx context.Context, jobName string, limit int, before int64) ([]RunRecord, error)
	PruneRuns(ctx context.Context, before time.Time) error
	// CloseStale ends the rows still running that started before startedBefore.
	CloseStale(ctx context.Context, startedBefore, now time.Time) error
}

// defaultRetentionDays is how long self-host keeps history when no plan limit or env setting says
// otherwise.
const defaultRetentionDays = 30

const (
	// staleRunAfter is longer than any run lasts: a row still running by then has no server behind it.
	staleRunAfter = 24 * time.Hour
	// maxQueueRuns is how many finished runs one queue keeps.
	maxQueueRuns = 10_000
)

func (s *Service) runStore() RunStore {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	return s.runs
}

func (s *Service) setRunStore(st RunStore) {
	s.runsMu.Lock()
	s.runs = st
	s.runsMu.Unlock()
}

func (s *Service) retentionDays() int {
	if m := s.deps.Manifest(); m != nil && m.Limits != nil {
		if days := m.Limits.JobRunRetention(); days > 0 {
			return days
		}
	}
	if s.deps.DefaultRetentionDays > 0 {
		return s.deps.DefaultRetentionDays
	}
	return defaultRetentionDays
}

// pruneRuns trims completed history once a minute on the leader.
func (s *Service) pruneRuns(ctx context.Context, now time.Time) {
	st := s.runStore()
	if st == nil {
		return
	}
	if !s.lastPrune.IsZero() && now.Sub(s.lastPrune) < time.Minute {
		return
	}
	s.lastPrune = now
	if err := st.CloseStale(ctx, now.Add(-staleRunAfter), now); err != nil {
		s.log.WithError(err).Warn("timed jobs: could not close runs left running")
	}
	cutoff := now.Add(-time.Duration(s.retentionDays()) * 24 * time.Hour)
	if err := st.PruneRuns(ctx, cutoff); err != nil {
		s.log.WithError(err).Warn("timed jobs: could not prune run history")
	}
}

// Runs returns one page of a job's stored history, newest first. before is the id of the last row
// of the previous page; zero starts from the newest.
func (s *Service) Runs(ctx context.Context, jobName string, limit int, before int64) ([]RunRecord, error) {
	st := s.runStore()
	if st == nil {
		return nil, ErrHistoryOff
	}
	limit = boundedLimit(limit)
	return st.Runs(ctx, jobName, limit, before)
}

func boundedLimit(limit int) int {
	switch {
	case limit <= 0:
		return 50
	case limit > 200:
		return 200
	default:
		return limit
	}
}
