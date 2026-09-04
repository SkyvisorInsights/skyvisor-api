package aviation

import (
	"container/list"
	"context"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// DefaultCacheCapacity bounds the number of distinct cached lookups.
//
// Keys are flight numbers and list queries, so cardinality is unbounded by
// construction: without a ceiling the map grows for the lifetime of the
// process. The pod memory limit turns that into a periodic OOMKill rather than
// a harmless one. See internal/situation.PointCache for the same reasoning.
const DefaultCacheCapacity = 5000

// CachedSource wraps a Source with a short TTL cache and a simple rate gate.
// It is safe for concurrent use.
//
// The cache is fixed-capacity and evicts least-recently-used entries, so a
// stream of one-off lookups cannot push out a frequently requested flight.
type CachedSource struct {
	inner    Source
	ttl      time.Duration
	minGap   time.Duration
	capacity int

	mu       sync.Mutex
	entries  map[string]*list.Element
	order    *list.List
	lastCall time.Time
}

type cacheEntry struct {
	key       string
	flight    domain.Flight
	flights   []domain.Flight
	expiresAt time.Time
}

func NewCachedSource(inner Source, ttl, minGap time.Duration, capacity int) *CachedSource {
	if ttl <= 0 {
		ttl = 45 * time.Second
	}
	if minGap <= 0 {
		minGap = 200 * time.Millisecond
	}
	if capacity <= 0 {
		capacity = DefaultCacheCapacity
	}
	return &CachedSource{
		inner:    inner,
		ttl:      ttl,
		minGap:   minGap,
		capacity: capacity,
		entries:  make(map[string]*list.Element, capacity),
		order:    list.New(),
	}
}

// Len reports the number of cached entries, including any not yet reaped.
func (c *CachedSource) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// get returns a live entry and marks it most recently used. Expired entries are
// dropped on read, matching the previous lazy-expiry behaviour.
func (c *CachedSource) get(key string) (cacheEntry, bool) {
	element, ok := c.entries[key]
	if !ok {
		return cacheEntry{}, false
	}
	entry, _ := element.Value.(cacheEntry)
	if time.Now().After(entry.expiresAt) {
		c.order.Remove(element)
		delete(c.entries, key)
		return cacheEntry{}, false
	}
	c.order.MoveToFront(element)
	return entry, true
}

// put stores an entry as most recently used, evicting the oldest if the cache
// is at capacity.
func (c *CachedSource) put(entry cacheEntry) {
	if element, ok := c.entries[entry.key]; ok {
		element.Value = entry
		c.order.MoveToFront(element)
		return
	}
	c.entries[entry.key] = c.order.PushFront(entry)
	for len(c.entries) > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			return
		}
		evicted, _ := oldest.Value.(cacheEntry)
		c.order.Remove(oldest)
		delete(c.entries, evicted.key)
	}
}

func (c *CachedSource) Flight(ctx context.Context, number string) (domain.Flight, error) {
	key := "flight:" + normalizeFlightNumber(number)
	if flight, ok := c.getFlight(key); ok {
		return flight, nil
	}
	if err := c.waitGate(ctx); err != nil {
		return domain.Flight{}, err
	}
	flight, err := c.inner.Flight(ctx, number)
	if err != nil {
		return domain.Flight{}, err
	}
	c.putFlight(key, flight)
	return flight, nil
}

func (c *CachedSource) ListFlights(ctx context.Context, q ListQuery) ([]domain.Flight, error) {
	lister, ok := c.inner.(FlightLister)
	if !ok {
		return nil, ErrUnavailable
	}
	key := "list:" + q.cacheKey()
	if flights, ok := c.getList(key); ok {
		return flights, nil
	}
	if err := c.waitGate(ctx); err != nil {
		return nil, err
	}
	flights, err := lister.ListFlights(ctx, q)
	if err != nil {
		return nil, err
	}
	c.putList(key, flights)
	return flights, nil
}

func (c *CachedSource) getFlight(key string) (domain.Flight, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.get(key)
	if !ok {
		return domain.Flight{}, false
	}
	return entry.flight, true
}

func (c *CachedSource) putFlight(key string, flight domain.Flight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.put(cacheEntry{key: key, flight: flight, expiresAt: time.Now().Add(c.ttl)})
}

func (c *CachedSource) getList(key string) ([]domain.Flight, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.get(key)
	if !ok {
		return nil, false
	}
	out := make([]domain.Flight, len(entry.flights))
	copy(out, entry.flights)
	return out, true
}

func (c *CachedSource) putList(key string, flights []domain.Flight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	copied := make([]domain.Flight, len(flights))
	copy(copied, flights)
	c.put(cacheEntry{key: key, flights: copied, expiresAt: time.Now().Add(c.ttl)})
}

func (c *CachedSource) waitGate(ctx context.Context) error {
	c.mu.Lock()
	wait := c.minGap - time.Since(c.lastCall)
	if wait > 0 {
		c.mu.Unlock()
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		c.mu.Lock()
	}
	c.lastCall = time.Now()
	c.mu.Unlock()
	return nil
}
