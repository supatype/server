// Package keyspacetest provides an in-memory keyspace.Client for tests.
//
// Four packages had each grown their own stub of the cache (restcache, admin,
// the gateway and the platform middleware) and each stubbed only the methods
// its own tests happened to reach. A stub that does not really store anything
// cannot tell a hit from a miss, which is exactly what the cache's tests are
// about, and a stub per package means a change to the interface is discovered
// four times.
//
// This one stores. It also lets a test say "this call fails", because the
// interesting behaviour in every consumer is what happens when the cache is
// there but will not answer.
package keyspacetest

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/supatype/server/internal/data/keyspace"
)

// Client is an in-memory keyspace.Client.
//
// Safe for concurrent use, because the consumers are HTTP middlewares and their
// tests run under -race.
type Client struct {
	mu sync.Mutex

	values  map[string]entry
	tenants map[string]*keyspace.TenantConfig
	// sets records AddToExpiringSet members per key, which is how the MAU tally
	// is counted.
	sets map[string]map[string]time.Time

	// Failures. Each is returned instead of doing the operation.
	GetErr    error
	SetErr    error
	DelErr    error
	ScanErr   error
	TTLErr    error
	TenantErr error
	SetAddErr error

	// KeyLayout is what Layout reports: how the code under test names its keys.
	KeyLayout keyspace.KeyLayout

	// Unavailable makes Available report false, as a deployment with no cache
	// configured does.
	Unavailable bool

	// SetErrAfter makes SetBytes fail once this many have succeeded, which is
	// how a write that fails partway through a multi-step operation is
	// arranged. Zero means never.
	SetErrAfter int

	// ScanPageSize caps how many keys one ScanPage returns, so a consumer's
	// paging can be exercised. Zero means everything in one page.
	ScanPageSize int

	// vanishing are keys a scan returns and a read does not find, which is what
	// a key expiring between the two looks like. Real Valkey allows it, and a
	// consumer that assumes otherwise dereferences nothing.
	vanishing map[string]bool

	// Counts, for asserting that a cache was consulted rather than bypassed.
	Gets, Sets, Dels int

	// subscribers are the live Subscribe calls, so a test can publish to them and drop them.
	subscribers []*subscriber

	// SubscribeErr is returned by Subscribe instead of subscribing.
	SubscribeErr error

	// cursors maps a scan cursor to the last key that page returned.
	cursors    map[uint64]string
	nextCursor uint64
}

type entry struct {
	value []byte
	// expireAt is zero when the value does not expire, which is what a
	// ttlSeconds of zero or less means to SetBytes. Storing now+0 instead made
	// every such value already expired, so a test that wrote one and read it
	// back saw a miss.
	expireAt time.Time
}

// expiry turns a TTL in seconds into an instant, or zero for no expiry.
func expiry(ttlSeconds int) time.Time {
	if ttlSeconds <= 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(ttlSeconds) * time.Second)
}

// live reports whether an entry is still readable.
func (e entry) live() bool {
	return e.expireAt.IsZero() || time.Now().Before(e.expireAt)
}

// New returns an empty client.
func New() *Client {
	return &Client{
		values:    map[string]entry{},
		tenants:   map[string]*keyspace.TenantConfig{},
		sets:      map[string]map[string]time.Time{},
		cursors:   map[uint64]string{},
		vanishing: map[string]bool{},
	}
}

// WithTenant registers a tenant configuration and returns the client, so a test
// can set one up in a single expression.
func (c *Client) WithTenant(ref string, cfg *keyspace.TenantConfig) *Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tenants[ref] = cfg
	return c
}

// Put stores a value directly, bypassing the counters, so a test can arrange a
// hit without pretending to be the code under test.
func (c *Client) Put(key string, value []byte, ttlSeconds int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.values[key] = entry{value: value, expireAt: expiry(ttlSeconds)}
}

// PutVanishing stores a key a scan will return and a read will not find, which
// is a key that expired between the two.
func (c *Client) PutVanishing(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.values[key] = entry{value: []byte("gone")}
	c.vanishing[key] = true
}

// Keys returns every live key, sorted.
func (c *Client) Keys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	keys := make([]string, 0, len(c.values))
	for key, value := range c.values {
		if value.live() {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// SetMembers returns the members added to one expiring set, sorted.
func (c *Client) SetMembers(key string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	members := make([]string, 0, len(c.sets[key]))
	for member := range c.sets[key] {
		members = append(members, member)
	}
	sort.Strings(members)
	return members
}

func (c *Client) Available() bool { return !c.Unavailable }

func (c *Client) Layout() keyspace.KeyLayout { return c.KeyLayout }

func (c *Client) GetTenantConfig(_ context.Context, ref string) (*keyspace.TenantConfig, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.TenantErr != nil {
		return nil, c.TenantErr
	}
	return c.tenants[ref], nil
}

func (c *Client) GetBytes(_ context.Context, key string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Gets++
	if c.GetErr != nil {
		return nil, c.GetErr
	}
	found, ok := c.values[key]
	if !ok || !found.live() || c.vanishing[key] {
		return nil, nil
	}
	return found.value, nil
}

func (c *Client) SetBytes(_ context.Context, key string, value []byte, ttlSeconds int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Sets++
	if c.SetErr != nil {
		return c.SetErr
	}
	if c.SetErrAfter > 0 && c.Sets > c.SetErrAfter {
		return ErrFailed
	}
	c.values[key] = entry{value: value, expireAt: expiry(ttlSeconds)}
	return nil
}

func (c *Client) Del(_ context.Context, keys ...string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Dels++
	if c.DelErr != nil {
		return c.DelErr
	}
	for _, key := range keys {
		delete(c.values, key)
	}
	return nil
}

// ScanPage returns matching keys, one page at a time when ScanPageSize says so.
func (c *Client) ScanPage(_ context.Context, cursor uint64, pattern string, _ int) ([]string, uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ScanErr != nil {
		return nil, 0, c.ScanErr
	}
	prefix := strings.TrimSuffix(pattern, "*")
	var matched []string
	for key, value := range c.values {
		if value.live() && strings.HasPrefix(key, prefix) {
			matched = append(matched, key)
		}
	}
	sort.Strings(matched)

	// The cursor remembers the last key handed out, not an index into the match
	// set. Real Valkey guarantees that a key present throughout the scan is
	// returned at least once even while other keys are deleted, and callers
	// rely on that: the flush endpoint deletes as it pages. An index-based
	// cursor would skip keys as the set shrank under it, and the consumer would
	// look wrong when the fake was.
	after := c.cursors[cursor]
	remaining := matched[:0:0]
	for _, key := range matched {
		if after == "" || key > after {
			remaining = append(remaining, key)
		}
	}
	if len(remaining) == 0 {
		return nil, 0, nil
	}
	if c.ScanPageSize <= 0 || c.ScanPageSize >= len(remaining) {
		return remaining, 0, nil
	}

	page := remaining[:c.ScanPageSize]
	c.nextCursor++
	c.cursors[c.nextCursor] = page[len(page)-1]
	return page, c.nextCursor, nil
}

func (c *Client) TTLSeconds(_ context.Context, key string) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.TTLErr != nil {
		return 0, c.TTLErr
	}
	found, ok := c.values[key]
	if !ok {
		return -2, nil // Valkey's answer for a key that does not exist.
	}
	if found.expireAt.IsZero() {
		return -1, nil // And for one with no expiry.
	}
	return int(time.Until(found.expireAt).Seconds()), nil
}

func (c *Client) AddToExpiringSet(_ context.Context, key, member string, expireAt time.Time) error {
	if err := keyspace.CheckExpireAt(expireAt, time.Now()); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.SetAddErr != nil {
		return c.SetAddErr
	}
	if c.sets[key] == nil {
		c.sets[key] = map[string]time.Time{}
	}
	c.sets[key][member] = expireAt
	return nil
}

// subscriber is one Subscribe call that has not returned.
type subscriber struct {
	channel   string
	onMessage func(payload string)
	dropped   chan error
}

// Subscribe registers a listener on channel and blocks until ctx is done or Drop ends it.
func (c *Client) Subscribe(ctx context.Context, channel string, onSubscribed, onMessage func()) error {
	return c.SubscribeMessages(ctx, channel, onSubscribed, func(string) { onMessage() })
}

// SubscribeMessages is Subscribe for a listener that wants the payload.
func (c *Client) SubscribeMessages(ctx context.Context, channel string, onSubscribed func(), onMessage func(payload string)) error {
	c.mu.Lock()
	if c.SubscribeErr != nil {
		err := c.SubscribeErr
		c.mu.Unlock()
		return err
	}
	sub := &subscriber{channel: channel, onMessage: onMessage, dropped: make(chan error, 1)}
	c.subscribers = append(c.subscribers, sub)
	c.mu.Unlock()
	defer c.remove(sub)

	onSubscribed()
	select {
	case err := <-sub.dropped:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) remove(sub *subscriber) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, s := range c.subscribers {
		if s == sub {
			c.subscribers = append(c.subscribers[:i], c.subscribers[i+1:]...)
			return
		}
	}
}

// Publish delivers an empty message to every subscriber of channel and reports how many heard it.
func (c *Client) Publish(channel string) int { return c.PublishPayload(channel, "") }

// PublishPayload delivers payload to every subscriber of channel and reports how many heard it.
func (c *Client) PublishPayload(channel, payload string) int {
	c.mu.Lock()
	var heard []func(string)
	for _, s := range c.subscribers {
		if s.channel == channel {
			heard = append(heard, s.onMessage)
		}
	}
	c.mu.Unlock()
	for _, fn := range heard {
		fn(payload)
	}
	return len(heard)
}

// Subscribers is how many Subscribe calls on channel are live.
func (c *Client) Subscribers(channel string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range c.subscribers {
		if s.channel == channel {
			n++
		}
	}
	return n
}

// Drop ends every live subscription with err, as a lost connection does. Anything published
// before they are made again is not delivered.
func (c *Client) Drop(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.subscribers {
		select {
		case s.dropped <- err:
		default:
		}
	}
}

func (c *Client) Close() {}

// ErrFailed is a convenient failure for the *Err fields.
var ErrFailed = errors.New("keyspacetest: failing as instructed")

var _ keyspace.Client = (*Client)(nil)
