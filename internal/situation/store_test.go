package situation

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func observation(layer, sourceID, fingerprint string, score int, observedAt time.Time) Observation {
	return Observation{
		LayerID:       layer,
		SourceID:      sourceID,
		Fingerprint:   fingerprint,
		Category:      CategoryHazard,
		Severity:      SeverityWarning,
		SeverityScore: score,
		Headline:      sourceID,
		Geometry:      json.RawMessage(`{"type":"Point","coordinates":[1,2]}`),
		BBox:          BBox{MinLon: 1, MinLat: 2, MaxLon: 1, MaxLat: 2},
		ObservedAt:    observedAt,
		ExpiresAt:     observedAt.Add(time.Hour),
	}
}

func batchOf(layer string, observedAt time.Time, observations ...Observation) Batch {
	return Batch{LayerID: layer, Observations: observations, ObservedAt: observedAt}
}

func TestMemoryStoreApplyReportsAddedObservations(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

	delta, err := store.Apply(ctx, batchOf("sigmet.intl", now,
		observation("sigmet.intl", "a", "fp-a", 60, now),
		observation("sigmet.intl", "b", "fp-b", 90, now),
	), false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	if delta.Added != 2 {
		t.Errorf("Added = %d, want 2", delta.Added)
	}
	if delta.Updated != 0 || delta.Removed != 0 {
		t.Errorf("Updated/Removed = %d/%d, want 0/0", delta.Updated, delta.Removed)
	}
	// The delta drives the alert threshold, so it must carry the worst score in
	// the batch rather than the last one written.
	if delta.MaxSeverityScore != 90 {
		t.Errorf("MaxSeverityScore = %d, want 90", delta.MaxSeverityScore)
	}
}

func TestMemoryStoreApplyIsIdempotentForUnchangedFingerprints(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	batch := batchOf("sigmet.intl", now, observation("sigmet.intl", "a", "fp-a", 60, now))

	if _, err := store.Apply(ctx, batch, false); err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	delta, err := store.Apply(ctx, batch, false)
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}

	// A five-minute no-op refresh must not rewrite 141 rows or raise a
	// spurious delta, which is the whole reason Observation carries a
	// fingerprint.
	if delta.Added != 0 || delta.Updated != 0 {
		t.Errorf("Added/Updated = %d/%d, want 0/0", delta.Added, delta.Updated)
	}
}

func TestMemoryStoreApplyCountsChangedFingerprintAsUpdate(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

	if _, err := store.Apply(ctx, batchOf("sigmet.intl", now,
		observation("sigmet.intl", "a", "fp-a", 60, now)), false); err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	delta, err := store.Apply(ctx, batchOf("sigmet.intl", now,
		observation("sigmet.intl", "a", "fp-a-changed", 70, now)), false)
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}

	if delta.Updated != 1 || delta.Added != 0 {
		t.Errorf("Added/Updated = %d/%d, want 0/1", delta.Added, delta.Updated)
	}
}

func TestMemoryStoreApplyInReplaceModeDeletesAbsentObservations(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

	if _, err := store.Apply(ctx, batchOf("sigmet.intl", now,
		observation("sigmet.intl", "a", "fp-a", 60, now),
		observation("sigmet.intl", "b", "fp-b", 60, now),
	), true); err != nil {
		t.Fatalf("first Apply: %v", err)
	}

	// A SIGMET absent from the feed has been cancelled, not merely gone quiet.
	// Leaving it to expire would keep a withdrawn hazard on the map for hours.
	delta, err := store.Apply(ctx, batchOf("sigmet.intl", now,
		observation("sigmet.intl", "a", "fp-a", 60, now)), true)
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if delta.Removed != 1 {
		t.Errorf("Removed = %d, want 1", delta.Removed)
	}

	remaining, err := store.ListLayer(ctx, "sigmet.intl", LayerQuery{Now: now})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(remaining) != 1 || remaining[0].SourceID != "a" {
		t.Errorf("remaining = %+v, want only a", remaining)
	}
}

func TestMemoryStoreApplyInReplaceModeIsScopedToItsOwnLayer(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

	if _, err := store.Apply(ctx, batchOf("quake.usgs", now,
		observation("quake.usgs", "q1", "fp-q1", 50, now)), true); err != nil {
		t.Fatalf("seed other layer: %v", err)
	}
	if _, err := store.Apply(ctx, batchOf("sigmet.intl", now,
		observation("sigmet.intl", "a", "fp-a", 60, now)), true); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// A replace-mode write must never reach beyond its own layer, or the first
	// feed to refresh would wipe every other layer on the map.
	others, err := store.ListLayer(ctx, "quake.usgs", LayerQuery{Now: now})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(others) != 1 {
		t.Errorf("other layer has %d observations, want 1", len(others))
	}
}

func TestListLayerExcludesExpiredObservations(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

	stale := observation("sigmet.intl", "old", "fp-old", 60, now.Add(-4*time.Hour))
	stale.ExpiresAt = now.Add(-time.Hour)
	live := observation("sigmet.intl", "new", "fp-new", 60, now)

	if _, err := store.Apply(ctx, batchOf("sigmet.intl", now, stale, live), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	got, err := store.ListLayer(ctx, "sigmet.intl", LayerQuery{Now: now})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(got) != 1 || got[0].SourceID != "new" {
		t.Errorf("got %d observations %v, want only new", len(got), got)
	}
}

func TestListLayerFiltersToViewport(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

	near := observation("sigmet.intl", "near", "fp-near", 60, now)
	far := observation("sigmet.intl", "far", "fp-far", 60, now)
	far.BBox = BBox{MinLon: 100, MinLat: 40, MaxLon: 110, MaxLat: 50}

	if _, err := store.Apply(ctx, batchOf("sigmet.intl", now, near, far), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	viewport := &BBox{MinLon: -10, MinLat: -10, MaxLon: 10, MaxLat: 10}
	got, err := store.ListLayer(ctx, "sigmet.intl", LayerQuery{Now: now, BBox: viewport})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(got) != 1 || got[0].SourceID != "near" {
		t.Errorf("got %v, want only near", got)
	}
}
