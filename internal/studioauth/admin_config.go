package studioauth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/supatype/server/internal/studiobootstrap"
	"golang.org/x/sync/singleflight"
)

// StoredAdminConfig reads the admin config a push recorded in the database. It is a function so
// the choice below can be tested without one.
type StoredAdminConfig func(ctx context.Context) ([]byte, error)

// ResolveAdminConfig returns the admin config Studio should render. The database copy wins: a
// push linked from another machine records the config there and cannot write this server's
// admin-config.json, so the file alone leaves Studio saying nothing has been pushed. The file is
// the answer when the database holds none, which is a project pushed from this server's own folder
// before the database copy existed. os.ErrNotExist means neither has one.
func ResolveAdminConfig(ctx context.Context, stored StoredAdminConfig, path string) ([]byte, error) {
	if stored != nil {
		body, err := stored(ctx)
		switch {
		case err == nil && len(strings.TrimSpace(string(body))) > 0:
			return body, nil
		case err != nil && !errors.Is(err, studiobootstrap.ErrNoSchemaState):
			// An unreachable database must not hide a config the file can still serve.
			if fileBody, fileErr := ReadAdminConfigFile(path); fileErr == nil {
				return fileBody, nil
			}
			return nil, err
		}
	}
	return ReadAdminConfigFile(path)
}

// StoredAdminConfigFrom adapts the snapshot loader to StoredAdminConfig.
func StoredAdminConfigFrom(load func(ctx context.Context) (*studiobootstrap.Snapshot, error)) StoredAdminConfig {
	return func(ctx context.Context) ([]byte, error) {
		snap, err := load(ctx)
		if err != nil {
			return nil, err
		}
		return snap.AdminConfig, nil
	}
}

// adminConfigLoadTimeout bounds a shared load, which runs apart from any one request's context so
// that one caller giving up does not fail the others waiting on the same answer.
const adminConfigLoadTimeout = 10 * time.Second

// adminConfigCache is the state behind CachedAdminConfig.
type adminConfigCache struct {
	load   StoredAdminConfig
	ttl    time.Duration
	flight singleflight.Group

	mu     sync.Mutex
	body   []byte
	err    error // nil, or ErrNoSchemaState
	loaded time.Time
}

// CachedAdminConfig serves a stored admin config from memory for ttl. Admission reads the admin
// roles on every Studio request, and the config changes only on a push, so a few seconds of
// staleness costs nothing and saves a database round trip per request. A project that has not
// pushed yet is kept too, since it is asked about just as often. Other failures are not cached.
// The load runs outside the lock, once at a time, so a slow database holds up only the requests
// that need its answer.
func CachedAdminConfig(load StoredAdminConfig, ttl time.Duration) StoredAdminConfig {
	if load == nil {
		return nil
	}
	return (&adminConfigCache{load: load, ttl: ttl}).get
}

func (c *adminConfigCache) fresh() (body []byte, ok bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded.IsZero() || time.Since(c.loaded) >= c.ttl {
		return nil, false, nil
	}
	return c.body, true, c.err
}

func (c *adminConfigCache) get(ctx context.Context) ([]byte, error) {
	if body, ok, err := c.fresh(); ok {
		return body, err
	}
	ch := c.flight.DoChan("admin-config", func() (any, error) {
		return c.reload(context.WithoutCancel(ctx))
	})
	select {
	case res := <-ch:
		body, _ := res.Val.([]byte)
		return body, res.Err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *adminConfigCache) reload(ctx context.Context) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, adminConfigLoadTimeout)
	defer cancel()
	body, err := c.load(ctx)
	if err != nil && !errors.Is(err, studiobootstrap.ErrNoSchemaState) {
		return nil, err
	}
	c.mu.Lock()
	c.body, c.err, c.loaded = body, err, time.Now()
	c.mu.Unlock()
	return body, err
}
