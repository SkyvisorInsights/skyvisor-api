package aviation

import (
	"context"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// CachedSource wraps a Source with a short TTL cache and a simple rate gate.
// It is safe for concurrent use.
type CachedSource struct {
	inner    Source
	ttl      time.Duration
	minGap   time.Duration
	mu       sync.Mutex
	entries  map[string]cacheEntry
	lastCall time.Time
}

type cacheEntry struct {
	flight    domain.Flight
	flights   []domain.Flight
	expiresAt time.Time
}

func NewCachedSource(inner Source, ttl, minGap time.Duration) *CachedSource {
	if ttl <= 0 {
		ttl = 45 * time.Second
	}
	if minGap <= 0 {
		minGap = 200 * time.Millisecond
	}
	return &CachedSource{
		inner:   inner,
		ttl:     ttl,
		minGap:  minGap,
		entries: make(map[string]cacheEntry),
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
	entry, ok := c.entries[key]
	if !ok || time.Now().After(entry.expiresAt) {
		return domain.Flight{}, false
	}
	return entry.flight, true
}

func (c *CachedSource) putFlight(key string, flight domain.Flight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = cacheEntry{flight: flight, expiresAt: time.Now().Add(c.ttl)}
}

func (c *CachedSource) getList(key string) ([]domain.Flight, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || time.Now().After(entry.expiresAt) {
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
	c.entries[key] = cacheEntry{flights: copied, expiresAt: time.Now().Add(c.ttl)}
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
