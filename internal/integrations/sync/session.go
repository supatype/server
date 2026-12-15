package sync

import (
	"context"
	gosync "sync"

	"github.com/supatype/server/internal/integrations/spec"
)

// SessionSource reads the values saved on a tenant's connection (decision 37). *store.Store is the
// real one. A tenant with no connection has no values, and the source answers an empty map.
type SessionSource interface {
	SessionValues(ctx context.Context, integration, tenant string) (map[string]any, error)
}

// usesSession reports whether any row written for the source, or for its children, takes a column
// from the tenant's session values.
func usesSession(src spec.Source) bool {
	if len(src.Columns.FromSession) > 0 {
		return true
	}
	for _, c := range src.Children {
		if len(c.Columns.FromSession) > 0 {
			return true
		}
	}
	return false
}

// loadSession reads the tenant's session values once for a batch of rows. It reads nothing for a
// source that takes no column from them, or when no source of values is set: the columns are then
// left out of every row.
func loadSession(ctx context.Context, from SessionSource, src spec.Source, tenant string) (map[string]any, error) {
	if from == nil || !usesSession(src) {
		return nil, nil
	}
	if c, ok := ctx.Value(sessionCacheKey{}).(*sessionCache); ok {
		return c.get(ctx, from, src.Integration, tenant)
	}
	return from.SessionValues(ctx, src.Integration, tenant)
}

// stampSession returns the row with each fromSession column set to the tenant's value of that name.
// A name the tenant's connection does not hold leaves its column out of the row. The caller's row is
// not changed.
func stampSession(fromSession map[string]string, values map[string]any, row Row) Row {
	if len(fromSession) == 0 {
		return row
	}
	out := make(Row, len(row)+len(fromSession))
	for col, v := range row {
		out[col] = v
	}
	for col, name := range fromSession {
		if v, ok := values[name]; ok && v != nil {
			out[col] = scalar(v)
		}
	}
	return out
}

// sessionCache holds the values read for the tenants of one pass over a batch of events, so a tenant
// with many events in the batch is read once.
type sessionCache struct {
	mu     gosync.Mutex
	values map[[2]string]map[string]any
}

type sessionCacheKey struct{}

// withSessionCache returns a context whose loadSession calls share one read per tenant.
func withSessionCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, sessionCacheKey{}, &sessionCache{values: map[[2]string]map[string]any{}})
}

func (c *sessionCache) get(ctx context.Context, from SessionSource, integration, tenant string) (map[string]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := [2]string{integration, tenant}
	if v, ok := c.values[key]; ok {
		return v, nil
	}
	v, err := from.SessionValues(ctx, integration, tenant)
	if err != nil {
		return nil, err
	}
	c.values[key] = v
	return v, nil
}
