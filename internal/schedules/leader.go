package schedules

import (
	"context"
	"database/sql"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/supatype/server/internal/pgdial"
	"github.com/supatype/server/internal/serverdb"
)

// LockName names the advisory lock that makes one replica the leader of the clock.
const LockName = "supatype.schedules.leader"

// PgLeader elects the leader with a Postgres session-level advisory lock, as the change-log listener
// and the auth index worker do. The lock belongs to the connection that took it, so the lease holds
// one connection of the pool for as long as the replica leads, and a replica that dies or loses the
// connection frees the lock for another to take.
type PgLeader struct {
	db   *sql.DB
	name string
}

// NewPgLeader opens a pool on dsn, capped at one connection: the lease is all it is used for. It reads
// the DSN at once, so one that cannot be read is refused here. Opening does not connect; the first
// TryAcquire does.
func NewPgLeader(dsn string) (*PgLeader, error) {
	cfg, err := pgdial.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	return pgLeaderFor(cfg, LockName), nil
}

// NewPgLeaders is the clock's leader and the queues' locks, each on a connection of its own on dsn.
func NewPgLeaders(dsn string) (clock *PgLeader, queues *PgQueueLocks, err error) {
	cfg, err := pgdial.ParseConfig(dsn)
	if err != nil {
		return nil, nil, err
	}
	return pgLeaderFor(cfg, LockName), pgQueueLocksFor(cfg), nil
}

func pgLeaderFor(cfg *pgx.ConnConfig, name string) *PgLeader {
	db := stdlib.OpenDB(*cfg.Copy())
	db.SetMaxOpenConns(1)
	return &PgLeader{db: db, name: name}
}

// NewLeader elects a leader on a pool the caller made.
func NewLeader(db *sql.DB, name string) *PgLeader {
	return &PgLeader{db: db, name: name}
}

// TryAcquire takes the lock when no other session holds it. The connection goes back to the pool
// unless the lock was taken.
func (l *PgLeader) TryAcquire(ctx context.Context) (Lease, error) {
	lock, held, err := serverdb.TryAdvisoryLock(ctx, l.db, l.name)
	if err != nil || !held {
		return nil, err
	}
	return pgLease{lock}, nil
}

// pgLease is the held lock. Alive pings the lock's own connection: when it is gone so is the lock.
type pgLease struct{ *serverdb.AdvisoryLock }

// Release gives the leadership back. A failed unlock closes the lock's connection rather than
// handing it back, which ends the session and the lock (see serverdb.AdvisoryLock.Release).
func (p pgLease) Release(ctx context.Context) {
	_, _ = p.AdvisoryLock.Release(ctx)
}
