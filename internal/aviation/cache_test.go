package aviation

import (
	"context"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestCachedSourceHitsTTL(t *testing.T) {
	t.Parallel()
	inner := &countingSource{flight: domain.Flight{Number: "TP1363", Status: "active"}}
	cached := NewCachedSource(inner, time.Minute, time.Millisecond, 0)
	ctx := context.Background()
	if _, err := cached.Flight(ctx, "TP1363"); err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, err := cached.Flight(ctx, "TP1363"); err != nil {
		t.Fatalf("second: %v", err)
	}
	if inner.calls != 1 {
		t.Fatalf("inner calls = %d, want 1", inner.calls)
	}
}

func TestCachedSourceEvictsBeyondCapacity(t *testing.T) {
	t.Parallel()
	inner := &countingSource{flight: domain.Flight{Status: "active"}}
	cached := NewCachedSource(inner, time.Minute, time.Nanosecond, 3)
	ctx := context.Background()

	for _, number := range []string{"TP1", "TP2", "TP3", "TP4", "TP5"} {
		if _, err := cached.Flight(ctx, number); err != nil {
			t.Fatalf("lookup %s: %v", number, err)
		}
	}

	if got := cached.Len(); got != 3 {
		t.Fatalf("cached entries = %d, want 3", got)
	}
}

func TestCachedSourceKeepsRecentlyUsedEntry(t *testing.T) {
	t.Parallel()
	inner := &countingSource{flight: domain.Flight{Status: "active"}}
	cached := NewCachedSource(inner, time.Minute, time.Nanosecond, 2)
	ctx := context.Background()

	// TP1 and TP2 fill the cache; touching TP1 makes TP2 the least recently used.
	for _, number := range []string{"TP1", "TP2", "TP1"} {
		if _, err := cached.Flight(ctx, number); err != nil {
			t.Fatalf("lookup %s: %v", number, err)
		}
	}
	callsBeforeEviction := inner.calls

	// TP3 evicts TP2, so TP1 still answers from cache and TP2 must refetch.
	if _, err := cached.Flight(ctx, "TP3"); err != nil {
		t.Fatalf("lookup TP3: %v", err)
	}
	if _, err := cached.Flight(ctx, "TP1"); err != nil {
		t.Fatalf("lookup TP1 after eviction: %v", err)
	}
	if inner.calls != callsBeforeEviction+1 {
		t.Fatalf("inner calls = %d, want %d: TP1 should still be cached", inner.calls, callsBeforeEviction+1)
	}
}

type countingSource struct {
	flight domain.Flight
	calls  int
}

func (c *countingSource) Flight(context.Context, string) (domain.Flight, error) {
	c.calls++
	return c.flight, nil
}
