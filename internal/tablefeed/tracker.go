package tablefeed

import (
	"context"
)

// Why a request cannot use the cache, as the cache's statistics name it.
const (
	ReasonUnconfigured = "invalidation_unconfigured"
	ReasonFeedDown     = "invalidation_feed_down"
	ReasonUnknownTable = "invalidation_unknown_table"
	// ReasonUnresolvedRelationship is an embed with no direct foreign key to its parent, which PostgREST
	// may join through a junction table the request never names.
	ReasonUnresolvedRelationship = "invalidation_unresolved_relationship"
	// ReasonUnknownColumn is a name that is not a column of its table: a computed field.
	ReasonUnknownColumn = "invalidation_unknown_column"
	// ReasonRestrictedField is a table with a column read restriction, whose values can depend on rows
	// outside the tables the request names.
	ReasonRestrictedField = "invalidation_restricted_field"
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

// Dependencies is the part of a cache key for an answer read as r says, from schema. part is empty and
// reason says why when the answer must not come from, or go to, the cache. It never waits on anything:
// it reads memory.
func (t *Tracker) Dependencies(schema string, r Read) (part, reason string) {
	if !t.feed.Live() {
		return "", ReasonFeedDown
	}
	s := t.policies.snap.Load()
	if s == nil {
		return "", ReasonUnknownTable
	}
	keys, everything, reason := s.check(schema, r)
	if reason != "" {
		return "", reason
	}
	part, live := t.feed.Part(keys, everything)
	if !live {
		return "", ReasonFeedDown
	}
	return part + "|fp=" + s.fingerprint, ""
}

// PoliciesChanged reports whether the catalogue differs from what the policy picture was read from.
func (t *Tracker) PoliciesChanged(ctx context.Context, q Querier) (bool, error) {
	return t.policies.Changed(ctx, q)
}
