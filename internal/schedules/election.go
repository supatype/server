package schedules

import (
	"context"
	"time"

	"github.com/supatype/server/internal/pgdial"
)

// NewNamedLeader elects one replica by an advisory lock called name, on one connection of its own.
func NewNamedLeader(dsn, name string) (*PgLeader, error) {
	cfg, err := pgdial.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	return pgLeaderFor(cfg, name), nil
}

// Election holds the leadership of one loop across its passes. One goroutine uses it.
type Election struct {
	Leader Leader
	lease  Lease
}

// Lead reports whether this replica leads, taking the leadership when it is free.
func (e *Election) Lead(ctx context.Context) (bool, error) {
	if e.lease != nil && e.lease.Alive(ctx) {
		return true, nil
	}
	e.Resign()
	lease, err := e.Leader.TryAcquire(ctx)
	if err != nil {
		return false, err
	}
	e.lease = lease
	return lease != nil, nil
}

// Resign gives the leadership back, so another replica need not wait for this one to vanish.
func (e *Election) Resign() {
	if e.lease == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	e.lease.Release(ctx)
	e.lease = nil
}
