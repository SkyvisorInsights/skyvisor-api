package situation

import (
	"container/list"
	"sync"
	"time"
)

// PointCache is a fixed-capacity, TTL-bounded cache of point lookups.
//
// Capped deliberately, unlike the in-process cache in internal/aviation, which
// has no eviction and grows per distinct key forever. Keys here are arbitrary
// coordinates, so cardinality is unbounded by construction and a cache without
// a ceiling is a slow memory leak rather than a hypothetical one.
//
// Least-recently-used rather than insert-ordered: a busy airport should survive
// a stream of one-off lookups from people panning around the map.
type PointCache struct {
	mu       sync.Mutex
	capacity int
	ttl      time.Duration

	entries map[string]*list.Element
	order   *list.List

	now func() time.Time
}

type cacheEntry struct {
	key       string
	value     any
	expiresAt time.Time
}

// NewPointCache builds a fixed-capacity, TTL-bounded cache.
func NewPointCache(capacity int, ttl time.Duration) *PointCache {
	return &PointCache{
		capacity: capacity,
		ttl:      ttl,
		entries:  make(map[string]*list.Element, max(capacity, 1)),
		order:    list.New(),
		now:      func() time.Time { return time.Now().UTC() },
	}
}

func (c *PointCache) Get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	element, ok := c.entries[key]
	if !ok {
		return nil, false
	}

	entry := element.Value.(*cacheEntry)
	// Weather at a point goes stale quickly, and serving a half-hour-old
	// observation as current is worse than fetching again.
	if c.now().After(entry.expiresAt) {
		c.order.Remove(element)
		delete(c.entries, key)
		return nil, false
	}

	c.order.MoveToFront(element)
	return entry.value, true
}

func (c *PointCache) Put(key string, value any) {
	// A misconfigured zero capacity means "store nothing", not "unbounded".
	if c.capacity <= 0 {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	expiresAt := c.now().Add(c.ttl)

	if element, ok := c.entries[key]; ok {
		entry := element.Value.(*cacheEntry)
		entry.value, entry.expiresAt = value, expiresAt
		c.order.MoveToFront(element)
		return
	}

	c.entries[key] = c.order.PushFront(&cacheEntry{key: key, value: value, expiresAt: expiresAt})

	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*cacheEntry).key)
	}
}

func (c *PointCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}
