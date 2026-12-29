package schedules

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/supatype/server/internal/pgdial"
)

// lockPrefix starts the name each queue's advisory lock is keyed by.
const lockPrefix = "supatype.queues:"

// lockTimeout bounds one statement on the locks' connection, so a dead network path cannot stall a
// queue's pass for longer.
const lockTimeout = 5 * time.Second

// PgQueueLocks holds the queues' advisory locks, all on one connection of its own. Losing that
// connection frees them for another replica.
type PgQueueLocks struct {
	cfg     *pgx.ConnConfig
	timeout time.Duration

	// mu guards the connection and what is held on it.
	mu   sync.Mutex
	conn *pgx.Conn
	held map[string]bool
}

// NewPgQueueLocks locks on dsn. It does not connect until a lock is asked for.
func NewPgQueueLocks(dsn string) (*PgQueueLocks, error) {
	cfg, err := pgdial.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	return pgQueueLocksFor(cfg), nil
}

func pgQueueLocksFor(cfg *pgx.ConnConfig) *PgQueueLocks {
	return &PgQueueLocks{cfg: cfg.Copy(), timeout: lockTimeout, held: map[string]bool{}}
}

// Lock takes the queue's lock, or checks that the connection holding it is still there.
func (l *PgQueueLocks) Lock(ctx context.Context, queue string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	if l.conn == nil || l.conn.IsClosed() {
		l.discard()
		conn, err := pgx.ConnectConfig(ctx, l.cfg)
		if err != nil {
			return false, err
		}
		l.conn = conn
	}
	if l.held[queue] {
		if err := l.conn.Ping(ctx); err != nil {
			l.discard()
			return false, err
		}
		return true, nil
	}
	var got bool
	err := l.conn.QueryRow(ctx, `select pg_try_advisory_lock(hashtextextended($1, 0))`, lockPrefix+queue).Scan(&got)
	if err != nil {
		l.discard()
		return false, err
	}
	if got {
		l.held[queue] = true
	}
	return got, nil
}

// Unlock gives one queue's lock back. A connection that will not is closed, which frees it too.
func (l *PgQueueLocks) Unlock(ctx context.Context, queue string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held[queue] {
		return
	}
	delete(l.held, queue)
	l.exec(ctx, `select pg_advisory_unlock(hashtextextended($1, 0))`, lockPrefix+queue)
}

// Close gives every lock back.
func (l *PgQueueLocks) Close(ctx context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Asked for by name first: closing alone frees them only once the server has noticed.
	l.exec(ctx, `select pg_advisory_unlock_all()`)
	l.discard()
}

func (l *PgQueueLocks) exec(ctx context.Context, sql string, args ...any) {
	if l.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	if _, err := l.conn.Exec(ctx, sql, args...); err != nil {
		l.discard()
	}
}

// discard closes the connection and forgets what was held on it. The caller holds mu.
func (l *PgQueueLocks) discard() {
	clear(l.held)
	if l.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = l.conn.Close(ctx)
	l.conn = nil
}
