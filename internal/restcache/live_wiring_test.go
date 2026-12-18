package restcache

import (
	"context"
	"testing"

	"github.com/supatype/server/internal/tablefeed"
)

// wireInvalidation attaches the table-change tracking to a live cache's deps, as the server does: a
// tracker for the database, subscribed on the same keyspace the answers are kept in, with the policy
// snapshot read once the test's tables exist.
func wireInvalidation(t *testing.T, fx *liveFixture, d Deps) Deps {
	t.Helper()
	tracker := tablefeed.NewTracker(fx.dbName(t))
	if err := tracker.RefreshPolicies(context.Background(), fx.pool); err != nil {
		t.Fatalf("reading the policies: %v", err)
	}
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go tracker.Run(ctx, fx.cache, tablefeed.DefaultTiming)
	d.Invalidation = tracker
	return d
}
