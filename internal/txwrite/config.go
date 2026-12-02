package txwrite

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/supatype/server/internal/modelhooks"
)

// AppRole is the one database role a call runs as. It equals studioauth.AppMCPRole; a test pins that.
const AppRole = "authenticated"

// Pool is the narrow pgx surface the path uses (*pgxpool.Pool satisfies it).
type Pool interface {
	Acquire(ctx context.Context) (*pgxpool.Conn, error)
}

// Budget bounds one call end to end. Total must end before the MCP's 15s upstream timeout (D3).
type Budget struct {
	Total           time.Duration // 13s: the whole call
	Hooks           time.Duration // 7s for every validator and before hook of a call (S5)
	HookConcurrency int           // 4 hook calls at once within one step (S5)
	Statement       time.Duration // 5s per statement
	Lock            time.Duration // 2s waiting for a lock
}

// DefaultBudget is design D3.
func DefaultBudget() Budget {
	return Budget{Total: 13 * time.Second, Hooks: 7 * time.Second, HookConcurrency: 4, Statement: 5 * time.Second, Lock: 2 * time.Second}
}

// idleInTransaction is how long a transaction may sit with no statement before the database ends it.
const idleInTransaction = 6 * time.Second

// Config is fixed at start.
type Config struct {
	Pool Pool // the data pool (D1); nil turns the path off
	// AcquireTimeout is how long a call waits for a free connection before it answers busy. Default 2s.
	AcquireTimeout time.Duration
	// ExtraSearchPath is PostgREST's db-extra-search-path (D2), appended to the profile schema.
	ExtraSearchPath []string
	Budget          Budget
	// Managed and ProjectRef say what this server is. A managed server with no project ref resolves
	// its project per request, and this package holds one pool for the process, so it refuses.
	Managed    bool
	ProjectRef string
}

func (c Config) withDefaults() Config {
	if c.AcquireTimeout <= 0 {
		c.AcquireTimeout = 2 * time.Second
	}
	d := DefaultBudget()
	if c.Budget.Total <= 0 {
		c.Budget.Total = d.Total
	}
	if c.Budget.Hooks <= 0 {
		c.Budget.Hooks = d.Hooks
	}
	if c.Budget.HookConcurrency <= 0 {
		c.Budget.HookConcurrency = d.HookConcurrency
	}
	if c.Budget.Statement <= 0 {
		c.Budget.Statement = d.Statement
	}
	if c.Budget.Lock <= 0 {
		c.Budget.Lock = d.Lock
	}
	return c
}

// Executor runs the transaction path. It holds no per-call state beyond the after hooks still running.
type Executor struct {
	cfg    Config
	runner *modelhooks.Runner
	after  *modelhooks.AfterRows
	// pending counts the after hooks of committed writes that are still being called.
	pending sync.WaitGroup
	// slots holds each caller to one data pool connection at a time.
	slots userSlots
}

// Option adds to an Executor what Config cannot carry.
type Option func(*Executor)

// WithHooks gives the write path the project's validators and hooks: the same runner and after-row
// rules the REST middleware is built from, so the two cannot disagree. Without it a write runs no hooks.
func WithHooks(runner *modelhooks.Runner, after *modelhooks.AfterRows) Option {
	return func(e *Executor) { e.runner, e.after = runner, after }
}

// New builds an Executor.
func New(cfg Config, opts ...Option) *Executor {
	e := &Executor{cfg: cfg.withDefaults()}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// Drain waits for the after hooks of committed writes, or until ctx ends. A server calls it on
// shutdown, and a test before it looks at what a hook did.
func (e *Executor) Drain(ctx context.Context) error {
	done := make(chan struct{})
	go func() { e.pending.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Available reports whether the path can run on this server, as the 503 it would answer otherwise.
// The routes call it before anything else, and /app-mcp/models uses it to leave _bulk and SQL tools
// out of tools/list.
func (e *Executor) Available() error {
	switch {
	case e == nil || e.cfg.Pool == nil:
		return errUnavailable("no data database is configured")
	case e.cfg.Managed && e.cfg.ProjectRef == "":
		return errUnavailable("this server serves several projects and has no pool for one of them")
	}
	return nil
}

// HooksWired reports whether writes through this executor run the project's validators and hooks (see
// WithHooks). The gateway's tests use it to pin that the one executor both bulk calls and SQL tools run on
// is built with them, since an executor built without them writes without any rule the REST path enforces.
func (e *Executor) HooksWired() bool { return e != nil && e.runner != nil }
