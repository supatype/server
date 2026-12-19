package tablefeed

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// slowQuerier answers every query with no rows, slowly, and notices two reads in flight at once.
type slowQuerier struct {
	inFlight, overlapped atomic.Int32
}

type noRows struct{ pgx.Rows }

func (noRows) Next() bool { return false }
func (noRows) Err() error { return nil }
func (noRows) Close()     {}

func (q *slowQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	if q.inFlight.Add(1) > 1 {
		q.overlapped.Add(1)
	}
	defer q.inFlight.Add(-1)
	time.Sleep(5 * time.Millisecond)
	return noRows{}, nil
}

// Two reads of the catalogue at once could finish in either order, and the older could overwrite the
// newer. They take turns, so the snapshot in place is from the latest read to finish.
func TestPolicyRefreshesTakeTurns(t *testing.T) {
	var p Policies
	q := &slowQuerier{}
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Refresh(context.Background(), q); err != nil {
				t.Errorf("Refresh: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := q.overlapped.Load(); got != 0 {
		t.Errorf("%d queries ran while another refresh was reading", got)
	}
	if !p.Loaded() {
		t.Error("no snapshot after the refreshes")
	}
}
