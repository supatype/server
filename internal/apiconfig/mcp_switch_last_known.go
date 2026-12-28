package apiconfig

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// lastKnownSwitchFor is how long a switch that can no longer be read is still served from the last
// read. An operation turned off meanwhile stays on for at most this long.
const lastKnownSwitchFor = 5 * time.Minute

// LastKnownMCPSwitch answers from the last switch it read while the store cannot be read. Three slow
// reads stop the keyspace client for 30 seconds, and without this every tool was gone for as long.
// It is for serving calls only: an operator reading or changing the switch goes to the store.
type LastKnownMCPSwitch struct {
	store MCPSwitchReader
	now   func() time.Time

	mu    sync.Mutex
	known map[string]knownSwitch
}

type knownSwitch struct {
	sw      MCPSwitch
	readAt  time.Time
	failing bool
}

// NewLastKnownMCPSwitch reads through to store. A nil store stays nil, which Overlay lays nothing for.
func NewLastKnownMCPSwitch(store MCPSwitchReader) MCPSwitchReader {
	if store == nil {
		return nil
	}
	return &LastKnownMCPSwitch{store: store, now: time.Now, known: map[string]knownSwitch{}}
}

// Get returns the store's error when it has read no switch for tenant, or none recently enough.
func (l *LastKnownMCPSwitch) Get(ctx context.Context, tenant string) (MCPSwitch, error) {
	start := l.now()
	sw, err := l.store.Get(ctx, tenant)

	l.mu.Lock()
	defer l.mu.Unlock()
	last, ok := l.known[tenant]
	if err == nil {
		// A slow read that began before the one kept must not bring back an older switch.
		if !ok || !start.Before(last.readAt) {
			l.keep(tenant, knownSwitch{sw: sw, readAt: start})
		}
		return sw, nil
	}
	if !ok || start.Sub(last.readAt) > lastKnownSwitchFor {
		return nil, err
	}
	if !last.failing {
		logrus.WithError(err).Warn("app MCP: runtime switch unreadable, serving the last one read")
		last.failing = true
		l.known[tenant] = last
	}
	return last.sw, nil
}

// keep remembers k. A tenant seen for the first time clears out those too old to serve, so names
// made up in a request header cannot pile up.
func (l *LastKnownMCPSwitch) keep(tenant string, k knownSwitch) {
	if _, ok := l.known[tenant]; !ok {
		maps.DeleteFunc(l.known, func(_ string, old knownSwitch) bool { return k.readAt.Sub(old.readAt) > lastKnownSwitchFor })
	}
	l.known[tenant] = k
}
