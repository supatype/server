package txwrite

import (
	"context"
	"sync"
)

// userSlots holds each caller to one data pool connection at a time (review M5). Without it a single
// user with two slow calls in flight can hold every connection of a small pool (2 on Free) for the
// whole budget, and every other user's calls answer busy.
//
// A slot is keyed by the caller's sub and the project, and is taken before a connection is acquired, so
// a second concurrent call waits in the same acquire timeout the pool has. Entries are counted and
// dropped when nobody holds or waits on them, so the map does not grow with the number of users seen.
type userSlots struct {
	mu    sync.Mutex
	slots map[string]*userSlot
}

type userSlot struct {
	ch   chan struct{}
	refs int
}

// take waits for the slot of key until ctx ends. The returned func gives it back, and a second call does nothing: Tx.Close may be called twice.
func (u *userSlots) take(ctx context.Context, key string) (func(), error) {
	u.mu.Lock()
	if u.slots == nil {
		u.slots = map[string]*userSlot{}
	}
	s := u.slots[key]
	if s == nil {
		s = &userSlot{ch: make(chan struct{}, 1)}
		u.slots[key] = s
	}
	s.refs++
	u.mu.Unlock()

	select {
	case s.ch <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-s.ch; u.drop(key, s) }) }, nil
	case <-ctx.Done():
		u.drop(key, s)
		return nil, ctx.Err()
	}
}

func (u *userSlots) drop(key string, s *userSlot) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if s.refs--; s.refs == 0 {
		delete(u.slots, key)
	}
}

// slotKey is who a connection is held for: the caller's sub within this project.
func slotKey(id Identity, projectRef string) string {
	sub, _ := id.Claims["sub"].(string)
	return projectRef + "\x00" + sub
}
