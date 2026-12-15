package mcpserver

import (
	"container/list"
	"sync"
)

// DefaultKeyVersionLimit bounds how many tenants' key versions are remembered. A tenant that is evicted
// goes back to version 1 and costs one retry the next time it is called.
const DefaultKeyVersionLimit = 4096

// keyVersions remembers, per tenant, the highest key version a gateway has said it holds. A tenant not in
// it is at version 1. It is bounded and evicts the least recently used tenant, and is safe for concurrent
// use.
type keyVersions struct {
	limit int

	mu      sync.Mutex
	order   *list.List // front is the most recently used; elements are *keyVersionEntry
	entries map[string]*list.Element
}

type keyVersionEntry struct {
	tenant  string
	version int
}

func newKeyVersions(limit int) *keyVersions {
	if limit < 1 {
		limit = DefaultKeyVersionLimit
	}
	return &keyVersions{limit: limit, order: list.New(), entries: map[string]*list.Element{}}
}

// get is the tenant's version, 1 when none is known.
func (k *keyVersions) get(tenant string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	if el, ok := k.entries[tenant]; ok {
		k.order.MoveToFront(el)
		return el.Value.(*keyVersionEntry).version
	}
	return 1
}

// raise stores version for the tenant when it is higher than the one known, and never lowers one. It
// reports whether it stored anything.
func (k *keyVersions) raise(tenant string, version int) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if el, ok := k.entries[tenant]; ok {
		entry := el.Value.(*keyVersionEntry)
		k.order.MoveToFront(el)
		if version <= entry.version {
			return false
		}
		entry.version = version
		return true
	}
	if version <= 1 {
		return false
	}
	k.entries[tenant] = k.order.PushFront(&keyVersionEntry{tenant: tenant, version: version})
	for k.order.Len() > k.limit {
		oldest := k.order.Back()
		k.order.Remove(oldest)
		delete(k.entries, oldest.Value.(*keyVersionEntry).tenant)
	}
	return true
}

func (k *keyVersions) size() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.order.Len()
}
