// Package schedules runs the manifest's timed jobs and the queues' declared handlers. The server
// keeps the clock: one replica at a time is the leader (a Postgres advisory lock, as the change-log
// listener picks its reader), and on a short tick it works out which jobs are due and calls each one's edge function (the one the app
// reaches at /functions/v1/<name>), with an internal token as the bearer.
//
// Behaviour, all of it the conservative choice and none of it stored:
//   - A run missed because nothing was leading (a restart, a failover, a long pause) is not made up.
//     A job that is due runs once, however many ticks it missed.
//   - A job is skipped while its previous run is still going, so a slow function never piles up calls.
//   - Times are UTC; a cron expression has five fields; an `every` interval is measured from the Unix
//     epoch, so every replica agrees on when it is due and a failover keeps the cadence.
//   - A run that fails is logged and not retried. The next one is made when it comes due.
//   - Each run is kept in integrations.job_runs and logged with its name, outcome and duration, and
//     never with what it sent or what the function answered.
package schedules

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules/spec"
)

// DefaultTick is how often the leader looks for due jobs. A job is never more than this late.
const DefaultTick = 5 * time.Second

// releaseTimeout bounds giving the leadership back at shutdown.
const releaseTimeout = 5 * time.Second

// What a run came to.
const (
	OutcomeOK          = "ok"
	OutcomeRejected    = "rejected"
	OutcomeUnavailable = "unavailable"
	OutcomeError       = "error"
)

// Result is what one call came to: the outcome, the status when the function refused, and a reason
// for the log when the call did not get an answer. It never carries a payload.
type Result struct {
	Outcome string `json:"outcome"`
	Status  int    `json:"status,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Detail is what a queue handler's run stores; nil for a timed job.
	Detail *RunDetail `json:"-"`
	// Unreached is a call that never got to the function, so it was not an attempt at the messages.
	Unreached bool `json:"-"`
}

// Invoker calls a job's function. due is the moment the job was scheduled for.
type Invoker interface {
	Invoke(ctx context.Context, job *spec.Job, due time.Time) Result
}

// Lease is the leadership one replica holds.
type Lease interface {
	// Alive reports whether the lease is still held.
	Alive(ctx context.Context) bool
	// Release gives the leadership back.
	Release(ctx context.Context)
}

// Leader elects the one replica that keeps the clock.
type Leader interface {
	// TryAcquire takes the leadership if no other replica holds it. A nil Lease with a nil error means
	// another replica leads.
	TryAcquire(ctx context.Context) (Lease, error)
}

// Deps is everything the service needs from the gateway.
type Deps struct {
	// Manifest returns the manifest being served right now. It is read on every tick and never held,
	// so a job added or removed by a push is followed without a restart.
	Manifest func() *proxy.RouteManifest
	Leader   Leader
	Invoker  Invoker
	// Off, when set, says why timed jobs are not running on this server (one process answering for
	// many projects, or no database to elect a leader in). The service then only waits for shutdown.
	Off string
	// Now is the clock. Nil means time.Now; tests move it.
	Now func() time.Time
	// Tick is how often due jobs are looked for. Zero means DefaultTick.
	Tick time.Duration
	// DSN is the project database where run history is stored. Empty and Runs nil means this
	// service keeps results in memory only (tests use a RunStore instead).
	DSN string
	// Runs is a pre-opened run store, or nil to open one from DSN when Run starts.
	Runs RunStore
	// DefaultRetentionDays is how long self-host keeps history when no plan limit says otherwise.
	DefaultRetentionDays int
	// Queues is what the queue handlers need beyond the above.
	Queues QueueDeps
}

// state is the clock's view of one job while this replica leads.
type state struct {
	job         *spec.Job
	fingerprint string
	next        time.Time
}

// Service is the timed jobs of one server process.
type Service struct {
	deps Deps
	log  *logrus.Entry

	// Used by one goroutine, the one running Step.
	lease    Lease
	states   map[string]*state
	reported string

	// leading is whether this replica holds the lease, for the admin list to read from request goroutines.
	leading atomic.Bool

	// compiled is the manifest's schedules as last compiled, see compiledJobs. Read by the clock and by
	// the admin list, so it has its own lock.
	compiledMu sync.Mutex
	compiled   compiledJobs

	mu      sync.Mutex
	running map[string]bool
	results map[string]LastResult
	wg      sync.WaitGroup

	runsMu    sync.Mutex
	runs      RunStore
	lastPrune time.Time

	// handlers answers IsQueueHandler. Nil where this server works no queues.
	handlers *handlerSet
}

// New builds the service. It does nothing until Run.
func New(deps Deps) *Service {
	if deps.Manifest == nil {
		deps.Manifest = func() *proxy.RouteManifest { return nil }
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Tick <= 0 {
		deps.Tick = DefaultTick
	}
	if deps.Off == "" && (deps.Leader == nil || deps.Invoker == nil) {
		deps.Off = "no leader election or no way to call functions"
	}
	svc := &Service{
		deps:    deps,
		log:     logrus.WithField("component", "schedules"),
		states:  map[string]*state{},
		running: map[string]bool{},
		results: map[string]LastResult{},
	}
	if deps.Runs != nil {
		svc.runs = deps.Runs
	}
	svc.handlers = newHandlerSet(deps, svc.log.WithField("component", "queues"))
	return svc
}

// Off is why timed jobs are not running on this server, or "" when they are.
func (s *Service) Off() string { return s.deps.Off }

// Run keeps the clock until ctx ends, then waits for the runs in flight (which ctx has cancelled) and
// gives the leadership back.
func (s *Service) Run(ctx context.Context) {
	if s.deps.Off != "" {
		s.log.Info("timed jobs are off: " + s.deps.Off + " (queue handlers are off with them)")
		<-ctx.Done()
		return
	}
	if s.runStore() == nil && s.deps.DSN != "" {
		if !s.openRuns(ctx) {
			return
		}
	}
	queuesDone := s.startQueues(ctx)
	tick := time.NewTicker(s.deps.Tick)
	defer tick.Stop()
	for {
		s.Step(ctx)
		select {
		case <-ctx.Done():
			// The lease goes back once the timed runs end: a queue's batch may use the whole
			// shutdown grace, and the next leader's clock must not wait for it.
			s.stop()
			<-queuesDone
			return
		case <-tick.C:
		}
	}
}

// startQueues runs the queue dispatcher on its own goroutine, so no queue delays the clock. The
// channel closes when it has stopped, at once when there is nothing to work queues with.
func (s *Service) startQueues(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	d := s.queueDispatcher()
	if d == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		d.run(ctx)
	}()
	return done
}

// queueDispatcher builds the dispatcher from what was given, or from the project database.
func (s *Service) queueDispatcher() *dispatcher {
	deps := s.deps.Queues
	if pg, ok := s.runStore().(*PgRunStore); ok {
		if deps.Store == nil {
			deps.Store = NewPgQueueStore(pg.pool)
		}
		if deps.Notifier == nil && s.deps.DSN != "" {
			deps.Notifier = PgNotifier{DSN: s.deps.DSN}
		}
	}
	if deps.Invoker == nil {
		deps.Invoker, _ = s.deps.Invoker.(BatchInvoker)
	}
	if deps.Store == nil || deps.Invoker == nil {
		return nil
	}
	return newDispatcher(deps, dispatcherHost{
		leading: s.leading.Load, runs: s.runStore, now: s.deps.Now,
		log: s.log.WithField("component", "queues"),
	})
}

// openRuns opens the project database and applies the integrations migrations, retrying until it
// succeeds or the server stops. Timed jobs do not run until history can be stored.
func (s *Service) openRuns(ctx context.Context) bool {
	for ctx.Err() == nil {
		st, err := OpenPgRunStore(ctx, s.deps.DSN)
		if err == nil {
			s.setRunStore(st)
			return true
		}
		s.log.WithError(err).Warn("timed jobs: run history store is not available yet")
		select {
		case <-ctx.Done():
			return false
		case <-time.After(10 * time.Second):
		}
	}
	return false
}

// stop waits for the runs in flight and gives the leadership back.
func (s *Service) stop() {
	s.wg.Wait()
	if s.lease == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	s.lease.Release(ctx)
	s.lease = nil
	s.leading.Store(false)
}

// Step is one pass of the clock: take or keep the leadership, follow the manifest, and start each job
// that is due. It is what Run does every tick.
func (s *Service) Step(ctx context.Context) {
	if s.runStore() == nil && s.deps.DSN != "" {
		return
	}
	if !s.lead(ctx) {
		return
	}
	now := s.deps.Now()
	s.pruneRuns(ctx, now)
	s.follow(s.currentJobs(), now)
	for _, name := range slices.Sorted(maps.Keys(s.states)) {
		st := s.states[name]
		if st.next.IsZero() || now.Before(st.next) {
			continue
		}
		due := st.next
		// From now, not from the run that was due: a run missed while a tick was late is not made up.
		st.next = st.job.Next(now)
		s.launch(ctx, st.job, due)
	}
}

// lead reports whether this replica is the leader, taking the leadership when it is free and dropping
// its view of the jobs when it loses it, so the next leader's clock starts from its own now.
func (s *Service) lead(ctx context.Context) bool {
	if s.lease != nil {
		if s.lease.Alive(ctx) {
			return true
		}
		s.log.Warn("timed jobs: lost the leadership; another replica may take over")
		s.lease.Release(ctx)
		s.lease = nil
		s.leading.Store(false)
		s.states = map[string]*state{}
	}
	lease, err := s.deps.Leader.TryAcquire(ctx)
	if err != nil {
		s.reportOnce("could not ask for the leadership: " + err.Error())
		return false
	}
	if lease == nil {
		return false
	}
	s.lease = lease
	s.leading.Store(true)
	s.log.Info("timed jobs: this replica keeps the clock")
	return true
}

// currentJobs compiles the manifest's schedules, reporting each entry that is left out once.
func (s *Service) currentJobs() []*spec.Job {
	jobs, errs := s.compiledJobs()
	if joined := errors.Join(errs...); joined != nil {
		s.reportOnce("schedules left out: " + joined.Error())
	}
	return jobs
}

// reportOnce logs a problem when it differs from the last one logged, so a tick that meets the same
// problem again stays quiet.
func (s *Service) reportOnce(problem string) {
	if problem == s.reported {
		return
	}
	s.reported = problem
	s.log.Error("timed jobs: " + problem)
}

// follow makes the clock's states match the jobs the manifest names now: a new or changed job's next
// run is worked out from now, an unchanged one keeps its own, and a removed one stops.
func (s *Service) follow(jobs []*spec.Job, now time.Time) {
	seen := make(map[string]bool, len(jobs))
	for _, job := range jobs {
		seen[job.Name] = true
		fingerprint := job.Fingerprint()
		if st := s.states[job.Name]; st != nil && st.fingerprint == fingerprint {
			continue
		}
		next := job.Next(now)
		if next.IsZero() {
			s.log.WithField("schedule", job.Name).Warn("timed jobs: this schedule never comes due, so it will not run")
		}
		s.states[job.Name] = &state{job: job, fingerprint: fingerprint, next: next}
	}
	for name := range s.states {
		if !seen[name] {
			delete(s.states, name)
		}
	}
}

// launch starts one run unless the job's previous run is still going.
func (s *Service) launch(ctx context.Context, job *spec.Job, due time.Time) {
	if !s.begin(job.Name) {
		s.skip(ctx, job.Name, TriggerTimer)
		return
	}
	s.wg.Add(1)
	go s.execute(ctx, job, due)
}

// skip notes a run that was not made because the job's previous run is still going.
func (s *Service) skip(ctx context.Context, name, trigger string) LastResult {
	s.log.WithField("schedule", name).Warn("timed jobs: run skipped, the previous run is still going")
	now := s.deps.Now()
	reason := "the previous run is still going"
	res := LastResult{
		Result:  Result{Outcome: OutcomeSkipped, Reason: reason},
		Trigger: trigger, At: now,
	}
	if st := s.runStore(); st != nil {
		storeCtx, cancel := detachedContext(ctx)
		if err := st.RecordSkipped(storeCtx, name, trigger, now, reason); err != nil {
			s.log.WithError(err).Warn("timed jobs: could not record a skipped run")
		}
		cancel()
	}
	s.record(name, res)
	return res
}

// begin marks the job as running, or reports false when it already is.
func (s *Service) begin(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[name] {
		return false
	}
	s.running[name] = true
	return true
}

func (s *Service) finish(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, name)
}

// execute is one timer run, on its own goroutine.
func (s *Service) execute(ctx context.Context, job *spec.Job, due time.Time) {
	defer s.wg.Done()
	defer s.finish(job.Name)
	s.run(ctx, job, due, TriggerTimer)
}

// run makes the call, keeps its result as the job's last one, and logs it with the job's name and how
// long it took. The caller holds the job's running mark.
func (s *Service) run(ctx context.Context, job *spec.Job, due time.Time, trigger string) LastResult {
	start := s.deps.Now()
	st := s.runStore()
	var runID int64
	if st != nil {
		storeCtx, cancel := detachedContext(ctx)
		id, err := st.StartRun(storeCtx, job.Name, trigger, start)
		cancel()
		if err != nil {
			s.log.WithError(err).Warn("timed jobs: could not record the start of a run")
		} else {
			runID = id
		}
	}
	last := LastResult{Result: s.deps.Invoker.Invoke(ctx, job, due), Trigger: trigger, At: start}
	last.DurationMs = s.deps.Now().Sub(start).Milliseconds()
	if st != nil && runID != 0 {
		storeCtx, cancel := detachedContext(ctx)
		if err := st.FinishRun(storeCtx, runID, s.deps.Now(), last.Result, last.DurationMs); err != nil {
			s.log.WithError(err).Warn("timed jobs: could not record the end of a run")
		}
		cancel()
	}
	s.record(job.Name, last)
	s.logRun(job, last)
	return last
}

// detachedContext records history even when the run's context was cancelled by a shutdown.
func detachedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

// logRun logs one run's outcome. It never logs what was sent or answered.
func (s *Service) logRun(job *spec.Job, res LastResult) {
	fields := logrus.Fields{
		"schedule":    job.Name,
		"function":    job.Schedule.Function,
		"outcome":     res.Outcome,
		"trigger":     res.Trigger,
		"duration_ms": res.DurationMs,
	}
	if res.Status != 0 {
		fields["status"] = res.Status
	}
	if res.Reason != "" {
		fields["reason"] = res.Reason
	}
	entry := s.log.WithFields(fields)
	if res.Outcome == OutcomeOK {
		entry.Info("timed job ran")
		return
	}
	entry.Warn("timed job did not complete")
}

// Errors RunNow answers with.
var (
	// ErrNoSuchJob is a name the manifest has no valid schedule for.
	ErrNoSuchJob = errors.New("no such scheduled job")
	// ErrOff is a server where timed jobs cannot run; the reason is in Off.
	ErrOff = errors.New("timed jobs are off on this server")
	// ErrHistoryOff is a server with no run history store open.
	ErrHistoryOff = errors.New("job run history is not available on this server")
)

// RunNow runs one job once, the way the timer does: the same call, with the same internal token and
// time limit, and the same rule that a job whose previous run is still going is skipped. It waits for
// the call and returns its result, which also becomes the job's last result.
//
// It runs on whichever replica was asked. Making the call needs only the manifest and the project's
// secret, which every replica has, so a request that lands on a replica that is not the leader needs no
// forwarding. The one thing a replica cannot know is that another is running the same job at the moment.
func (s *Service) RunNow(ctx context.Context, name string) (LastResult, error) {
	if s.deps.Off != "" {
		return LastResult{}, ErrOff
	}
	sched, ok := s.schedulesNow()[name]
	if !ok {
		return LastResult{}, ErrNoSuchJob
	}
	job, err := spec.Compile(name, sched)
	if err != nil {
		return LastResult{}, ErrNoSuchJob
	}
	if !s.begin(name) {
		return s.skip(ctx, name, TriggerManual), nil
	}
	defer s.finish(name)
	return s.run(ctx, job, s.deps.Now(), TriggerManual), nil
}
