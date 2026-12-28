// Declared queue handlers: the second thing the leader works, beside timed jobs. `supatype push`
// writes queues.config and the queues.* functions; the dispatcher here receives a queue's messages
// as the service role, calls the handler's edge function with them, and settles each one by what the
// function answers. A run is recorded per invocation in the same history as a timed job, under the
// job name queue:<q>.
//
//   - Messages are never held in a transaction or on a connection while the function runs. They are
//     hidden by the queue's visibility, which is renewed at half of it until the function returns.
//   - One batch at a time per queue; queues do not wait for each other or for timed jobs.
//   - Retry backoff and dead-lettering live in the database, so an empty receive ends a pass.
package schedules

import (
	"context"
	"encoding/json"
	"time"
)

// The most one call of a handler is sent, and the most queues.send takes for one message.
const (
	maxBatchBytes = 4 << 20
	maxSentBytes  = 1 << 20
)

// TriggerQueue is what started a queue handler's run.
const TriggerQueue = "queue"

// queueJobPrefix starts the job name of a queue handler's runs. A timed job's name cannot hold ':'.
const queueJobPrefix = "queue:"

// The kinds queues.settle takes.
const (
	kindAck   = "ack"
	kindRetry = "retry"
	kindDead  = "dead"
	kindRenew = "renew"
)

// The bounds of a handler, and what a row that leaves one out means.
const (
	defaultBatch      = 10
	maxBatch          = 100
	defaultTimeoutMs  = 30_000
	defaultVisibility = 30 * time.Second
)

// Queue is one row of queues.config that names a handler.
type Queue struct {
	Name       string
	Visibility time.Duration
	Handler    QueueHandler
	// Hold is the longest a message stays in the queue, and so the longest delay. Zero is unknown.
	Hold time.Duration
	// Unreadable is a handler this server could not read: the queue is not worked.
	Unreadable bool
}

// QueueHandler is the declared consumer of a queue.
type QueueHandler struct {
	Function string `json:"function"`
	Batch    int    `json:"batch"`
	// Timeout is in milliseconds, per batch.
	Timeout int `json:"timeout"`
}

// Message is one received message, as the function is sent it.
type Message struct {
	ID      string          `json:"id"`
	Attempt int             `json:"attempt"`
	Message json.RawMessage `json:"message"`
	SentAt  time.Time       `json:"sentAt"`
	// Oversize is a message too large to be sent to a handler; its body was not read.
	Oversize bool `json:"-"`
}

// Ack is one entry of the acks queues.settle takes.
type Ack struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	After  string `json:"after,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Unsettled is an ack queues.settle could not apply.
type Unsettled struct {
	ID    string
	Error string
}

// RunDetail is what a queue handler's run stores beside its outcome. IDs is every message of the
// batch; the counts are what settle applied.
type RunDetail struct {
	IDs     []string `json:"ids"`
	Acked   int      `json:"acked"`
	Retried int      `json:"retried"`
	Dead    int      `json:"dead"`
}

// QueueStore is the queues schema as the dispatcher uses it, as the service role.
type QueueStore interface {
	// Queues lists the queues that have a handler. A database with no queues schema has none.
	Queues(ctx context.Context) ([]Queue, error)
	Receive(ctx context.Context, queue, member string, limit int) ([]Message, error)
	Settle(ctx context.Context, queue, member string, acks []Ack) ([]Unsettled, error)
	Release(ctx context.Context, queue, member string) error
	// Delay reads a retry's after and caps it at limit, when limit is above zero. ok is false for one
	// that is not a finite delay of zero or more.
	Delay(ctx context.Context, after string, limit time.Duration) (delay string, ok bool, err error)
}

// Notifier listens for pg_topics_stamped on a connection of its own. Listen calls connected once it
// is listening and notified with each payload, and returns when the connection ends or ctx does.
type Notifier interface {
	Listen(ctx context.Context, connected func(), notified func(payload string)) error
}

// BatchCall is one call of a queue handler's function.
type BatchCall struct {
	Job      string
	Function string
	Timeout  time.Duration
	Body     callBody
}

// BatchInvoker calls a queue handler's function and hands back its answer.
type BatchInvoker interface {
	// Ready says why the function cannot be called, or nil.
	Ready(function string) error
	// Probe asks the worker whether it can take a call of the function, running no user code.
	Probe(ctx context.Context, function string) error
	// InvokeBatch makes the call. The answer is returned only when the outcome is OutcomeOK.
	InvokeBatch(ctx context.Context, call BatchCall) (Result, []byte)
}

// QueueDeps is what the queue dispatcher needs beyond the timed jobs' own. Left zero, the store and
// the notifier are built on the project database, and the invoker is Deps.Invoker.
type QueueDeps struct {
	Store    QueueStore
	Notifier Notifier
	Invoker  BatchInvoker
	// Locks holds one lock per queue, so that two replicas do not work one at once. Nil leaves it to the
	// clock's leadership.
	Locks QueueLocks
	// MemoryBytes is the most message bytes held at once across all queues. Zero takes it from the
	// container's memory limit.
	MemoryBytes int64
	// Poll is how often each queue is looked at without a notification. Zero means DefaultTick.
	Poll time.Duration
	// Refresh is how often queues.config is read. Zero means DefaultQueueRefresh.
	Refresh time.Duration
	// Grace is how long a running batch may finish at shutdown. Zero means utilities.ShutdownGrace.
	Grace time.Duration
}

// QueueLocks holds a lock per queue for this replica. Losing the connection loses them all.
type QueueLocks interface {
	// Lock takes the queue's lock, or reports that another replica has it. One already held is
	// checked and reported as taken.
	Lock(ctx context.Context, queue string) (bool, error)
	Unlock(ctx context.Context, queue string)
	// Close gives every lock back.
	Close(ctx context.Context)
}
