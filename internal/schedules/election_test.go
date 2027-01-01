package schedules

import (
	"context"
	"errors"
	"testing"
)

func TestAnElectionKeepsReplacesAndGivesBackTheLead(t *testing.T) {
	ctx := context.Background()
	db := &fakeDB{lockGranted: true}
	e := Election{Leader: leaderOn(db)}
	for range 2 {
		if leads, err := e.Lead(ctx); !leads || err != nil {
			t.Fatalf("Lead = %v, %v", leads, err)
		}
	}
	if _, _, asked := db.stats(); len(asked) != 1 {
		t.Errorf("the lock was asked for again while held: %v", asked)
	}
	e.Resign()
	e.Resign()
	if e.lease != nil {
		t.Error("the lead was kept after resigning")
	}
	// A lead whose connection was lost is taken again.
	e.lease = lostLease{}
	if leads, err := e.Lead(ctx); !leads || err != nil {
		t.Errorf("after losing the connection: Lead = %v, %v", leads, err)
	}
	e.Resign()
	db.lockGranted = false
	if leads, err := e.Lead(ctx); leads || err != nil {
		t.Errorf("another replica leads: Lead = %v, %v", leads, err)
	}
	e.Leader = failingLeader{}
	if leads, err := e.Lead(ctx); leads || err == nil {
		t.Errorf("a failed election: Lead = %v, %v", leads, err)
	}
}

type lostLease struct{}

func (lostLease) Alive(context.Context) bool { return false }
func (lostLease) Release(context.Context)    {}

type failingLeader struct{}

func (failingLeader) TryAcquire(context.Context) (Lease, error) {
	return nil, errors.New("no database")
}

func TestANamedLeaderRefusesAnAddressItCannotRead(t *testing.T) {
	if _, err := NewNamedLeader("postgres://[::1", "x"); err == nil {
		t.Error("an unreadable DSN was accepted")
	}
	if l, err := NewNamedLeader("postgres://localhost/none", "x"); err != nil || l.name != "x" {
		t.Errorf("leader = %+v, %v", l, err)
	}
}
