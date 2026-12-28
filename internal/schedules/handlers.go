// Which functions are queue handlers, asked by the gateway on every outside call to a function. Every
// replica answers, leader or not, so each reads queues.config for itself.

package schedules

import (
	"context"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	// handlerRetry is how soon queues.config is read again while no read has succeeded yet.
	handlerRetry = time.Second
	// handlerReadTimeout bounds how long a call waits for that read.
	handlerReadTimeout = 2 * time.Second
)

// handlerSet is the functions queues.config names as handlers, read when asked and kept for a refresh.
type handlerSet struct {
	store   QueueStore
	refresh time.Duration
	now     func() time.Time
	log     *logrus.Entry

	// reading lets one caller at a time read, and mu guards what was read.
	reading sync.Mutex
	mu      sync.Mutex
	// functions is nil until a read succeeds.
	functions map[string]bool
	readAt    time.Time
	failure   string
}

// newHandlerSet is nil where this server works no queues.
//
// A server on per-tenant manifests is one of those (deps.Off): it has no tenant's database to read
// queues.config from, so it cannot tell a handler from another function. In Supatype Cloud it does not
// front project functions: each project's gateway serves its own, and the shared server is routed only
// /auth/v1. A deployment that sent /functions/v1 through such a server would need the handlers' names
// in the tenant manifest.
func newHandlerSet(deps Deps, log *logrus.Entry) *handlerSet {
	if deps.Off != "" || deps.Queues.Store == nil {
		return nil
	}
	return &handlerSet{
		store: deps.Queues.Store, now: deps.Now, log: log,
		refresh: orDefault(deps.Queues.Refresh, DefaultQueueRefresh),
	}
}

// IsQueueHandler reports whether function works a queue. A failed read keeps what was last read. Until
// one succeeds no function is known to be a handler, so none is reported as one: the server cannot tell
// a handler from any other function, and reporting all of them would take every function down.
func (s *Service) IsQueueHandler(ctx context.Context, function string) bool {
	if s == nil || s.handlers == nil {
		return false
	}
	functions, fresh := s.handlers.current()
	if !fresh {
		functions = s.handlers.read(ctx)
	}
	return functions[function]
}

// current is the set as last read, and whether it is still due to be used without reading again.
func (h *handlerSet) current() (map[string]bool, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	wait := h.refresh
	if h.functions == nil {
		wait = handlerRetry
	}
	return h.functions, !h.readAt.IsZero() && h.now().Sub(h.readAt) < wait
}

// read reads queues.config, unless another caller did while this one waited. The read does not follow
// the caller's context, so a caller that hangs up cannot fail it for the next one.
func (h *handlerSet) read(ctx context.Context) map[string]bool {
	h.reading.Lock()
	defer h.reading.Unlock()
	if functions, fresh := h.current(); fresh {
		return functions
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), handlerReadTimeout)
	defer cancel()
	queues, err := h.store.Queues(ctx)
	return h.keep(queues, err)
}

// keep stores what a read came to, logging a failure when it differs from the last one.
func (h *handlerSet) keep(queues []Queue, err error) map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.readAt = h.now()
	if err != nil {
		if problem := err.Error(); problem != h.failure {
			h.failure = problem
			h.log.WithError(err).Error("queues: could not read which functions are handlers")
		}
		return h.functions
	}
	h.failure = ""
	h.functions = make(map[string]bool, len(queues))
	for _, q := range queues {
		if q.Handler.Function != "" {
			h.functions[q.Handler.Function] = true
		}
	}
	return h.functions
}
