package mcpserver

import (
	"testing"
	"time"
)

// A caller's key changes with each new token, so an entry whose time is up is never asked for again. Kept
// until the cache filled, those entries were most of the service's memory.
func TestTTLCacheKeepsNoExpiredEntryPastTheNextPut(t *testing.T) {
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	c := newTTLCache[int, int](1024, func() time.Time { return now })
	for i := range 100 {
		c.put(i, i, now.Add(5*time.Second))
		now = now.Add(time.Minute)
	}
	if n := c.size(); n != 1 {
		t.Fatalf("%d entries are held, want only the live one", n)
	}
}
