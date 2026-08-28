package situation

import (
	"testing"
	"time"
)

func TestPointCacheReturnsWhatItStored(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	cache := NewPointCache(4, time.Minute)
	cache.now = func() time.Time { return now }

	cache.Put("lisbon", "value")
	got, ok := cache.Get("lisbon")
	if !ok || got != "value" {
		t.Errorf("get = %v, %v", got, ok)
	}
	if _, ok := cache.Get("nowhere"); ok {
		t.Error("a key that was never stored was found")
	}
}

func TestPointCacheExpiresByTTL(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	cache := NewPointCache(4, time.Minute)
	cache.now = func() time.Time { return now }

	cache.Put("lisbon", "value")

	// Weather at a point goes stale quickly, and serving a half-hour-old
	// observation as current is worse than fetching again.
	cache.now = func() time.Time { return now.Add(61 * time.Second) }
	if _, ok := cache.Get("lisbon"); ok {
		t.Error("an expired entry was served")
	}
}

func TestPointCacheEvictsAtCapacity(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	cache := NewPointCache(3, time.Hour)
	cache.now = func() time.Time { return now }

	// The unbounded map in internal/aviation is the mistake this exists not to
	// repeat: keys here are arbitrary coordinates, so cardinality is unbounded
	// by construction and a cache without a ceiling is a slow memory leak.
	cache.Put("a", "1")
	cache.Put("b", "2")
	cache.Put("c", "3")
	cache.Put("d", "4")

	if cache.Len() > 3 {
		t.Errorf("cache holds %d entries, want at most 3", cache.Len())
	}
	if _, ok := cache.Get("a"); ok {
		t.Error("the oldest entry survived eviction")
	}
	if _, ok := cache.Get("d"); !ok {
		t.Error("the newest entry was evicted")
	}
}

func TestPointCacheKeepsRecentlyUsedEntries(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	cache := NewPointCache(3, time.Hour)
	cache.now = func() time.Time { return now }

	cache.Put("a", "1")
	cache.Put("b", "2")
	cache.Put("c", "3")

	// Reading "a" makes it the most recently used, so the next insert should
	// take "b" instead. Without this a busy airport is evicted by a stream of
	// one-off lookups.
	if _, ok := cache.Get("a"); !ok {
		t.Fatal("a was already gone")
	}
	cache.Put("d", "4")

	if _, ok := cache.Get("a"); !ok {
		t.Error("a recently read entry was evicted")
	}
	if _, ok := cache.Get("b"); ok {
		t.Error("the least recently used entry survived")
	}
}

func TestPointCacheOverwritesWithoutGrowing(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	cache := NewPointCache(2, time.Hour)
	cache.now = func() time.Time { return now }

	cache.Put("a", "1")
	cache.Put("a", "2")

	if cache.Len() != 1 {
		t.Errorf("cache holds %d entries after overwriting one key, want 1", cache.Len())
	}
	if got, _ := cache.Get("a"); got != "2" {
		t.Errorf("get = %v, want the newer value", got)
	}
}

func TestPointCacheWithNoCapacityStoresNothing(t *testing.T) {
	// A misconfigured zero capacity must not mean "unbounded".
	cache := NewPointCache(0, time.Hour)
	cache.Put("a", "1")
	if _, ok := cache.Get("a"); ok {
		t.Error("a zero-capacity cache stored an entry")
	}
}
