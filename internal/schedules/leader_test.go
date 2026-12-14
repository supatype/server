package schedules

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
)

// A database/sql driver that answers the three statements the leader runs, so its handling of the
// lock, a lost connection and a failed unlock is tested without a database.
type fakeDB struct {
	mu          sync.Mutex
	lockGranted bool
	lockErr     error
	pingErr     error
	unlockErr   error
	connectErr  error
	asked       []string
	opened      int
	closed      int
}

func (f *fakeDB) Connect(context.Context) (driver.Conn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.connectErr != nil {
		return nil, f.connectErr
	}
	f.opened++
	return &fakeConn{db: f}, nil
}

func (f *fakeDB) Driver() driver.Driver { return nil }

func (f *fakeDB) stats() (opened, closed int, asked []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opened, f.closed, append([]string(nil), f.asked...)
}

type fakeConn struct{ db *fakeDB }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (c *fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("not used") }

func (c *fakeConn) Close() error {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	c.db.closed++
	return nil
}

func (c *fakeConn) Ping(context.Context) error {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	return c.db.pingErr
}

func (c *fakeConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	switch {
	case strings.Contains(query, "pg_try_advisory_lock"):
		c.db.asked = append(c.db.asked, "lock:"+args[0].Value.(string))
		if c.db.lockErr != nil {
			return nil, c.db.lockErr
		}
		return &boolRows{value: c.db.lockGranted}, nil
	case strings.Contains(query, "pg_advisory_unlock"):
		c.db.asked = append(c.db.asked, "unlock:"+args[0].Value.(string))
		if c.db.unlockErr != nil {
			return nil, c.db.unlockErr
		}
		return &boolRows{value: true}, nil
	}
	return nil, errors.New("unexpected query: " + query)
}

// boolRows is one row of one boolean column.
type boolRows struct {
	value bool
	done  bool
}

func (r *boolRows) Columns() []string { return []string{"held"} }
func (r *boolRows) Close() error      { return nil }

func (r *boolRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.value
	return nil
}

func leaderOn(db *fakeDB) *PgLeader {
	pool := sql.OpenDB(db)
	pool.SetMaxOpenConns(1)
	return NewLeader(pool, "test-lock")
}

func TestTheLeaderTakesTheLockOnAConnectionItKeeps(t *testing.T) {
	db := &fakeDB{lockGranted: true}
	lease, err := leaderOn(db).TryAcquire(t.Context())
	if err != nil || lease == nil {
		t.Fatalf("TryAcquire = %v, %v", lease, err)
	}
	if opened, closed, asked := db.stats(); opened != 1 || closed != 0 || len(asked) != 1 || asked[0] != "lock:test-lock" {
		t.Errorf("opened %d closed %d asked %v: the lock's connection must stay open while it leads", opened, closed, asked)
	}
	if !lease.Alive(t.Context()) {
		t.Error("a lease on a live connection is not alive")
	}
	lease.Release(t.Context())
	if _, closed, asked := db.stats(); len(asked) != 2 || asked[1] != "unlock:test-lock" || closed != 0 {
		t.Errorf("released: closed %d asked %v; want the unlock on the same connection, which goes back to the pool", closed, asked)
	}
}

func TestAnotherReplicasLeadershipLeavesNoLeaseAndNoConnectionHeld(t *testing.T) {
	db := &fakeDB{lockGranted: false}
	pool := sql.OpenDB(db)
	pool.SetMaxOpenConns(1)
	lease, err := NewLeader(pool, "test-lock").TryAcquire(t.Context())
	if err != nil || lease != nil {
		t.Fatalf("TryAcquire = %v, %v; want no lease and no error", lease, err)
	}
	// With the pool capped at one, the connection must have gone back: a second ask gets it.
	if _, err := NewLeader(pool, "test-lock").TryAcquire(t.Context()); err != nil {
		t.Errorf("the connection was not given back: %v", err)
	}
}

func TestALockQueryThatFailsIsAnError(t *testing.T) {
	db := &fakeDB{lockErr: errors.New("boom")}
	lease, err := leaderOn(db).TryAcquire(t.Context())
	if lease != nil || err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("TryAcquire = %v, %v", lease, err)
	}
}

func TestACannotConnectIsAnError(t *testing.T) {
	db := &fakeDB{connectErr: errors.New("connection refused")}
	lease, err := leaderOn(db).TryAcquire(t.Context())
	if lease != nil || err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("TryAcquire = %v, %v", lease, err)
	}
}

func TestALeaseOnADeadConnectionIsNotAlive(t *testing.T) {
	db := &fakeDB{lockGranted: true}
	lease, err := leaderOn(db).TryAcquire(t.Context())
	if err != nil || lease == nil {
		t.Fatalf("TryAcquire = %v, %v", lease, err)
	}
	db.mu.Lock()
	db.pingErr = driver.ErrBadConn
	db.mu.Unlock()
	if lease.Alive(t.Context()) {
		t.Error("a lease whose connection fails its ping is alive")
	}
}

// When the unlock fails the connection may still hold the lock, so it is closed, which ends the
// session and the lock with it, and is not handed back to the pool.
func TestAFailedUnlockClosesTheConnectionRatherThanReturningItToThePool(t *testing.T) {
	db := &fakeDB{lockGranted: true, unlockErr: errors.New("connection reset")}
	lease, err := leaderOn(db).TryAcquire(t.Context())
	if err != nil || lease == nil {
		t.Fatalf("TryAcquire = %v, %v", lease, err)
	}
	lease.Release(t.Context())
	if _, closed, _ := db.stats(); closed != 1 {
		t.Errorf("the connection was closed %d times, want once", closed)
	}
}

func TestNewPgLeaderRefusesADSNItCannotRead(t *testing.T) {
	if _, err := NewPgLeader("postgres://user@host:notaport/db"); err == nil {
		t.Error("an unreadable DSN was accepted")
	}
}

func TestNewPgLeaderOpensAPoolWithoutConnecting(t *testing.T) {
	l, err := NewPgLeader("postgres://user@127.0.0.1:1/db")
	if err != nil || l == nil || l.name != LockName {
		t.Fatalf("NewPgLeader = %+v, %v", l, err)
	}
	if err := l.db.Close(); err != nil {
		t.Error(err)
	}
}
