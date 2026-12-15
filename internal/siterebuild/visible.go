package siterebuild

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/supatype/server/internal/proxy"
)

// RecheckEvery is how often the leader looks again for the next future visibleAt, whatever happened,
// so a row written by plain SQL or a manifest that changed is not missed for long.
const RecheckEvery = 15 * time.Minute

// NextVisible is the soonest future value of a watched table's visibleAt column across every watched
// table that has one (D8), or nil when none is in the future. The names come from the manifest and
// are quoted as identifiers, never spliced.
func NextVisible(ctx context.Context, q runner, schema string, watched map[string]proxy.TableSiteRebuild) (*time.Time, error) {
	var soonest *time.Time
	tables := make([]string, 0, len(watched))
	for table, entry := range watched {
		if entry.VisibleAt != "" {
			tables = append(tables, table)
		}
	}
	slices.Sort(tables)
	for _, table := range tables {
		at, err := nextFuture(ctx, q, schema, table, watched[table].VisibleAt)
		if err != nil {
			return nil, err
		}
		if at != nil && (soonest == nil || at.Before(*soonest)) {
			soonest = at
		}
	}
	return soonest, nil
}

func nextFuture(ctx context.Context, q runner, schema, table, column string) (*time.Time, error) {
	tbl := pgx.Identifier{schema, table}.Sanitize()
	col := pgx.Identifier{column}.Sanitize()
	var at *time.Time
	if err := q.QueryRow(ctx, `select min(`+col+`) from `+tbl+` where `+col+` > now()`).Scan(&at); err != nil {
		return nil, fmt.Errorf("reading the next %s.%s of %s: %w", table, column, schema, err)
	}
	if at != nil {
		utc := at.UTC()
		at = &utc
	}
	return at, nil
}

// NextVisible reads it on the store's pool.
func (s *Store) NextVisible(ctx context.Context, schema string, watched map[string]proxy.TableSiteRebuild) (*time.Time, error) {
	return NextVisible(ctx, s.pool, schema, watched)
}
