package schedules

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"

	// The driver behind sql.Open("pgx", ...).
	_ "github.com/jackc/pgx/v5/stdlib"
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

// NewPgLeader opens a pool on dsn, capped at one connection: the lease is all it is used for. Opening
// does not connect; the first TryAcquire does.
func NewPgLeader(dsn string) (*PgLeader, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &PgLeader{db: db, name: LockName}, nil
}

// NewLeader elects a leader on a pool the caller made.
func NewLeader(db *sql.DB, name string) *PgLeader {
	return &PgLeader{db: db, name: name}
}

// TryAcquire takes the lock when no other session holds it. The connection goes back to the pool
// unless the lock was taken.
func (l *PgLeader) TryAcquire(ctx context.Context) (Lease, error) {
	conn, err := l.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var held bool
	err = conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtext($1)::bigint)", l.name).Scan(&held)
	if err != nil || !held {
		return nil, errors.Join(err, conn.Close())
	}
	return &pgLease{conn: conn, name: l.name}, nil
}

type pgLease struct {
	conn *sql.Conn
	name string
}

// Alive pings the lease's own connection: when it is gone so is the lock.
func (p *pgLease) Alive(ctx context.Context) bool {
	return p.conn.PingContext(ctx) == nil
}

// Release unlocks on the connection that holds the lock. When the unlock fails the connection may
// still hold it, so it is closed rather than handed back, which ends the session and the lock.
func (p *pgLease) Release(ctx context.Context) {
	var unlocked bool
	err := p.conn.QueryRowContext(ctx, "SELECT pg_advisory_unlock(hashtext($1)::bigint)", p.name).Scan(&unlocked)
	if err != nil {
		// ErrBadConn from Raw makes database/sql close the driver connection, not reuse it.
		_ = p.conn.Raw(func(any) error { return driver.ErrBadConn })
		return
	}
	_ = p.conn.Close()
}
