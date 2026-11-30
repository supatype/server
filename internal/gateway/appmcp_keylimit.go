package gateway

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/ratelimit"
)

// The key exchange is the one app MCP route that takes no bearer, so it is the one an unknown caller
// can guess against. Each client address gets a small burst and then a slow refill, which a person
// pasting a key never reaches and a guessing loop does at once.
const (
	keyExchangeBurst  = 20
	keyExchangeRefill = 3 * time.Second
	// maxLimitedClients bounds the table; idle entries go first, and a table still full starts over.
	maxLimitedClients = 10000
	limiterIdle       = 10 * time.Minute
)

type clientLimit struct {
	limiter *ratelimit.BurstLimiter
	seen    time.Time
}

// clientLimiter limits calls per client address.
type clientLimiter struct {
	mu      sync.Mutex
	clients map[string]*clientLimit
	rate    conf.Rate
}

func newClientLimiter(burst int, refill time.Duration) *clientLimiter {
	return &clientLimiter{clients: map[string]*clientLimit{}, rate: conf.Rate{Events: float64(burst), OverTime: refill}}
}

// allow reports whether the client may make a call at now.
func (c *clientLimiter) allow(client string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.clients[client]
	if !ok {
		c.makeRoom(now)
		e = &clientLimit{limiter: ratelimit.NewBurstLimiter(c.rate)}
		c.clients[client] = e
	}
	e.seen = now
	return e.limiter.AllowAt(now)
}

func (c *clientLimiter) makeRoom(now time.Time) {
	if len(c.clients) < maxLimitedClients {
		return
	}
	for k, e := range c.clients {
		if now.Sub(e.seen) > limiterIdle {
			delete(c.clients, k)
		}
	}
	if len(c.clients) >= maxLimitedClients {
		c.clients = map[string]*clientLimit{}
	}
}

// keyClient is the client address a key exchange is limited by: the one the MCP named, which is
// trusted because the call carries the MCP's proof, else the address the call came from.
func keyClient(r *http.Request) string {
	if named := strings.TrimSpace(r.Header.Get(mcpproof.ClientIPHeader)); net.ParseIP(named) != nil {
		return named
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
