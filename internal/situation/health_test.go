package situation

import (
	"context"
	"testing"
	"time"
)

// healthStores runs the same contract against every Store implementation, so
// the memory store used in unit tests cannot drift from the Postgres store that
// runs in production.
func TestMemoryStoreHealthRoundTrip(t *testing.T) {
	assertHealthContract(t, NewMemoryStore())
}

func assertHealthContract(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 8, 28, 9, 0, 0, 0, time.UTC)

	// An unpolled layer reports zero rather than an error: the scheduler treats
	// "never fetched" and "fetched long ago" the same way, so a missing row must
	// not need special handling at every call site.
	initial, err := store.LoadHealth(ctx, "sigmet.intl")
	if err != nil {
		t.Fatalf("LoadHealth on an unknown layer: %v", err)
	}
	if initial.LayerID != "sigmet.intl" {
		t.Errorf("LayerID = %q", initial.LayerID)
	}
	if !initial.LastFetchedAt.IsZero() || initial.ConsecutiveFailures != 0 {
		t.Errorf("unpolled layer = %+v, want zero state", initial)
	}

	stored := SourceHealth{
		LayerID: "sigmet.intl",
		State: State{
			ETag:         `W/"abc123"`,
			LastModified: "Wed, 27 Aug 2026 13:00:00 GMT",
			ContentHash:  "deadbeef",
			Cursor:       "page-2",
		},
		LastFetchedAt:       now,
		LastSuccessAt:       now,
		ConsecutiveFailures: 0,
		ObservationCount:    141,
	}
	if err := store.SaveHealth(ctx, stored); err != nil {
		t.Fatalf("SaveHealth: %v", err)
	}

	loaded, err := store.LoadHealth(ctx, "sigmet.intl")
	if err != nil {
		t.Fatalf("LoadHealth: %v", err)
	}
	// The validators are the whole point of the table: losing one turns every
	// poll back into a full download.
	if loaded.State.ETag != stored.State.ETag {
		t.Errorf("ETag = %q", loaded.State.ETag)
	}
	if loaded.State.LastModified != stored.State.LastModified {
		t.Errorf("LastModified = %q", loaded.State.LastModified)
	}
	if loaded.State.ContentHash != stored.State.ContentHash {
		t.Errorf("ContentHash = %q", loaded.State.ContentHash)
	}
	if loaded.State.Cursor != stored.State.Cursor {
		t.Errorf("Cursor = %q", loaded.State.Cursor)
	}
	if loaded.ObservationCount != 141 {
		t.Errorf("ObservationCount = %d", loaded.ObservationCount)
	}
	if !loaded.LastSuccessAt.Equal(now) {
		t.Errorf("LastSuccessAt = %s", loaded.LastSuccessAt)
	}

	failed := loaded
	failed.LastFetchedAt = now.Add(time.Minute)
	failed.LastError = "unexpected status 502"
	failed.ConsecutiveFailures = 3
	if err := store.SaveHealth(ctx, failed); err != nil {
		t.Fatalf("SaveHealth after failure: %v", err)
	}

	after, err := store.LoadHealth(ctx, "sigmet.intl")
	if err != nil {
		t.Fatalf("LoadHealth after failure: %v", err)
	}
	if after.ConsecutiveFailures != 3 || after.LastError == "" {
		t.Errorf("failure state = %+v", after)
	}
	// A failed poll must not erase the last good validators, or the next
	// successful poll re-downloads a body it already had.
	if after.State.ETag != stored.State.ETag {
		t.Errorf("ETag was lost on failure: %q", after.State.ETag)
	}
	// Nor the moment it last actually worked, which is what freshness reports.
	if !after.LastSuccessAt.Equal(now) {
		t.Errorf("LastSuccessAt = %s, want it preserved across a failure", after.LastSuccessAt)
	}
}

func TestReapAlsoEnforcesARetentionCeiling(t *testing.T) {
	assertRetentionContract(t, NewMemoryStore())
}

// assertRetentionContract holds every Store to the same retention rule.
//
// ExpiresAt alone is not a bound: a feed is free to publish a validity window
// years out, and one that does would keep its rows forever. Retention is the
// backstop that makes table growth predictable regardless of what an upstream
// claims.
func assertRetentionContract(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	immortal := Observation{
		LayerID: "sigmet.intl", SourceID: "immortal", Fingerprint: "fp-immortal",
		Category: CategoryHazard, Severity: SeverityInfo, SeverityScore: 10,
		Headline:   "valid for years",
		ObservedAt: now.Add(-90 * 24 * time.Hour),
		ExpiresAt:  now.Add(365 * 24 * time.Hour),
	}
	current := Observation{
		LayerID: "sigmet.intl", SourceID: "current", Fingerprint: "fp-current",
		Category: CategoryHazard, Severity: SeverityInfo, SeverityScore: 10,
		Headline:   "recent",
		ObservedAt: now,
		ExpiresAt:  now.Add(time.Hour),
	}

	if _, err := store.Apply(ctx, Batch{
		LayerID:      "sigmet.intl",
		Observations: []Observation{immortal, current},
		ObservedAt:   now,
	}, false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	removed, err := store.Reap(ctx, now, now.Add(-30*24*time.Hour))
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if removed != 1 {
		t.Errorf("Reap removed %d rows, want 1", removed)
	}

	remaining, err := store.ListLayer(ctx, "sigmet.intl", LayerQuery{Now: now})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(remaining) != 1 || remaining[0].SourceID != "current" {
		t.Errorf("remaining = %+v, want only current", remaining)
	}
}
