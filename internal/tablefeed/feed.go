// Package tablefeed keeps the response cache honest about writes it did not see.
//
// The decode worker in pg_keyspace reads every committed change from the write-ahead log and, once a
// pass, publishes which tables changed. This package listens, counts the changes per table in memory,
// and hands the response cache a short string that changes whenever anything an answer depends on
// changed. The cache mixes that string into its key, so a write makes the old answers stop matching.
// A cache hit costs no round trip: the counts are read from memory.
//
// How stale an answer can be: a write is visible to the cache once the worker has applied its pass and the
// message has been delivered, so an answer can be served for up to one worker pass plus delivery after the
// commit that made it stale. That is the same bound the row cache has. It is a bound, not zero, and it is
// not hidden: a read that must see its own write should not ask to be cached.
//
// When the feed cannot be trusted (no database name, not subscribed, quiet for longer than a few passes) the
// cache bypasses rather than guess.
//
// The format of the messages is a contract with pg_keyspace, written down in the plan for the feed.
// The rules the state machine in Feed follows are that contract's subscriber rules.
package tablefeed

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Channel is the name the feed is published under, relative to the login. A tenant-scoped login is
// mapped by the keyspace to the tenant's own channel, as it is for its keys.
const Channel = "supacache:table_changes"

// minWindow is the shortest time the feed may be quiet before it counts as down.
const minWindow = 5 * time.Second

// maxVersions bounds the per-table counts. Past it the generation moves and the counts start again, which
// is safe because the generation is part of every key.
const maxVersions = 4096

// message is one drain pass, as the worker publishes it.
type message struct {
	V          int      `json:"v"`
	DB         string   `json:"db"`
	Epoch      string   `json:"epoch"`
	Seq        uint64   `json:"seq"`
	IntervalMS int64    `json:"interval_ms"`
	All        bool     `json:"all"`
	Tables     []string `json:"tables"`
}

// Feed is the state a subscriber keeps. Safe for concurrent use: the subscription writes it and every
// cacheable request reads it.
type Feed struct {
	db  string
	now func() time.Time

	mu       sync.RWMutex
	gen      uint64
	epoch    string
	lastSeq  uint64
	lastAt   time.Time
	window   time.Duration
	heard    bool
	versions map[string]uint64
	total    uint64
}

// NewFeed makes a feed for the database named db, which is the one messages must name to be heard. now
// is the clock; nil means time.Now.
func NewFeed(db string, now func() time.Time) *Feed {
	if now == nil {
		now = time.Now
	}
	return &Feed{db: db, now: now, versions: map[string]uint64{}}
}

// Subscribed records that the keyspace confirmed a subscription. Anything published before it was
// missed, so every answer kept so far stops matching, and the feed is not live until the next message
// for this database arrives.
func (f *Feed) Subscribed() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gen++
	f.epoch = ""
	f.lastSeq = 0
	f.heard = false
}

// Dropped records that the subscription ended. Whatever was published while it was down is gone, so
// every answer kept so far stops matching and the feed is not live until it is subscribed again and
// heard from.
func (f *Feed) Dropped() { f.Subscribed() }

// Message applies one published message. A message for another database is ignored. One that cannot be
// read is treated as a message that was lost, since it may have named a table.
func (f *Feed) Message(raw string) {
	var m message
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		f.lost()
		return
	}
	if m.DB != f.db {
		return
	}
	if m.V != 1 {
		// A format this code does not know: whatever it says is unreadable, and the feed stops being
		// live once the window passes, which is the safe outcome.
		f.lost()
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checkSequence(m)
	f.record(m)
	f.lastAt = f.now()
	f.window = max(3*time.Duration(m.IntervalMS)*time.Millisecond, minWindow)
	f.heard = true
}

// lost marks every answer kept so far as stale.
func (f *Feed) lost() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gen++
}

// checkSequence notices a message that was missed: a new epoch, or a number that skipped. The first
// message after a subscription has nothing to compare with, and Subscribed has already moved on.
func (f *Feed) checkSequence(m message) {
	switch {
	case f.epoch == "":
	case m.Epoch != f.epoch, m.Seq != f.lastSeq+1:
		f.gen++
	}
	f.epoch = m.Epoch
	f.lastSeq = m.Seq
}

// record counts what the message says changed.
func (f *Feed) record(m message) {
	if m.All {
		f.gen++
		return
	}
	for _, name := range m.Tables {
		key, ok := ParseQualified(name)
		if !ok {
			f.gen++
			continue
		}
		if _, seen := f.versions[key]; !seen && len(f.versions) >= maxVersions {
			f.gen++
			f.versions = map[string]uint64{}
		}
		f.versions[key]++
		f.total++
	}
}

// Live reports whether a message for this database arrived recently enough to trust. Quiet is not
// the same as nothing changed: the worker sends a message every pass even when no table changed.
func (f *Feed) Live() bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.liveLocked()
}

func (f *Feed) liveLocked() bool {
	return f.heard && f.now().Sub(f.lastAt) <= f.window
}

// Part is the piece of a cache key that changes when an answer reading these tables goes stale. tables
// are canonical keys (see Key), sorted and without repeats. everything means the answer depends on
// every table, which is counted by the sum of all changes instead. ok is false when the feed is not
// live, and then nothing may be served from the cache or stored in it.
func (f *Feed) Part(tables []string, everything bool) (part string, ok bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !f.liveLocked() {
		return "", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "g%d", f.gen)
	if everything {
		fmt.Fprintf(&b, "|*=%d", f.total)
		return b.String(), true
	}
	for _, t := range tables {
		fmt.Fprintf(&b, "|%s=%d", t, f.versions[t])
	}
	return b.String(), true
}

// Key is the canonical name of a table: schema and table with no quoting.
func Key(schema, table string) string { return schema + "." + table }

// SortedKeys returns the keys of set in order.
func SortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ParseQualified reads a name the way Postgres writes it with format('%I.%I', ...): two identifiers
// joined by a dot, each quoted with double quotes when it needs them, a quote inside one doubled. It
// returns the canonical key. A name that does not read as exactly two identifiers is not ok.
func ParseQualified(name string) (key string, ok bool) {
	schema, rest, ok := readIdent(name)
	if !ok || !strings.HasPrefix(rest, ".") {
		return "", false
	}
	table, rest, ok := readIdent(rest[1:])
	if !ok || rest != "" {
		return "", false
	}
	return Key(schema, table), true
}

// readIdent reads one identifier from the front of s and returns it with what follows.
func readIdent(s string) (ident, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if s[0] != '"' {
		end := strings.IndexByte(s, '.')
		if end < 0 {
			end = len(s)
		}
		return s[:end], s[end:], end > 0
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		if s[i] != '"' {
			b.WriteByte(s[i])
			continue
		}
		if i+1 < len(s) && s[i+1] == '"' {
			b.WriteByte('"')
			i++
			continue
		}
		return b.String(), s[i+1:], b.Len() > 0
	}
	return "", "", false
}
