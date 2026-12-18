package tablefeed

import (
	"context"
)

// Why a request cannot use the cache, as the cache's statistics name it.
const (
	ReasonUnconfigured = "invalidation_unconfigured"
	ReasonFeedDown     = "invalidation_feed_down"
	ReasonUnknownTable = "invalidation_unknown_table"
)

// Tracker answers the one question the response cache has: what, if anything, must be true of the
// database for an answer read from these tables to still be good.
type Tracker struct {
	feed     *Feed
	policies *Policies
}

// NewTracker makes a tracker for the database named db.
func NewTracker(db string) *Tracker {
	return &Tracker{feed: NewFeed(db, nil), policies: &Policies{}}
}

// Feed is the table-change feed, for the subscription and for tests.
func (t *Tracker) Feed() *Feed { return t.feed }

// Run subscribes to the feed on src until ctx is done.
func (t *Tracker) Run(ctx context.Context, src Source, timing Timing) {
	Run(ctx, t.feed, src, timing)
}

// RefreshPolicies reads which tables each table's row policies read.
func (t *Tracker) RefreshPolicies(ctx context.Context, q Querier) error {
	return t.policies.Refresh(ctx, q)
}

// Dependencies is the part of a cache key for an answer read from these tables of schema: the tables
// are the one in the path and every one embedded through select=. part is empty and reason says why
// when the answer must not come from, or go to, the cache. It never waits on anything: it reads
// memory.
func (t *Tracker) Dependencies(schema string, tables []string) (part, reason string) {
	if !t.feed.Live() {
		return "", ReasonFeedDown
	}
	keys := make([]string, 0, len(tables))
	for _, name := range tables {
		keys = append(keys, Key(schema, name))
	}
	resolved, everything, ok := t.policies.Resolve(keys)
	if !ok {
		return "", ReasonUnknownTable
	}
	part, live := t.feed.Part(resolved, everything)
	if !live {
		return "", ReasonFeedDown
	}
	return part, ""
}
