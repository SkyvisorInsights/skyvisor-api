//go:build integration

package situation

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/testsupport"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	pool := testsupport.Database(t, "situation")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `truncate table situation_observations, situation_sources, situation_places`); err != nil {
		t.Fatalf("clean test database: %v", err)
	}
	return pool
}

// TestPostgresStoreMatchesMemoryStoreContract runs the same behaviours the
// MemoryStore unit tests assert, against real Postgres. The two implementations
// must not drift: the unit tests are only trustworthy if production behaves the
// same way.
func TestPostgresStoreMatchesMemoryStoreContract(t *testing.T) {
	ctx := context.Background()
	store := NewPostgresStore(testPool(t))
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

	delta, err := store.Apply(ctx, batchOf("sigmet.intl", now,
		observation("sigmet.intl", "a", "fp-a", 60, now),
		observation("sigmet.intl", "b", "fp-b", 90, now),
	), false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if delta.Added != 2 || delta.MaxSeverityScore != 90 {
		t.Errorf("delta = %+v, want Added 2 and MaxSeverityScore 90", delta)
	}

	unchanged, err := store.Apply(ctx, batchOf("sigmet.intl", now,
		observation("sigmet.intl", "a", "fp-a", 60, now),
		observation("sigmet.intl", "b", "fp-b", 90, now),
	), false)
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if unchanged.Changed() {
		t.Errorf("re-applying an identical batch reported %+v, want no change", unchanged)
	}

	updated, err := store.Apply(ctx, batchOf("sigmet.intl", now,
		observation("sigmet.intl", "a", "fp-a-changed", 70, now),
		observation("sigmet.intl", "b", "fp-b", 90, now),
	), false)
	if err != nil {
		t.Fatalf("third Apply: %v", err)
	}
	if updated.Updated != 1 || updated.Added != 0 {
		t.Errorf("delta = %+v, want exactly one update", updated)
	}
}

func TestPostgresStoreReplaceModeIsScopedToItsOwnLayer(t *testing.T) {
	ctx := context.Background()
	store := NewPostgresStore(testPool(t))
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

	if _, err := store.Apply(ctx, batchOf("quake.usgs", now,
		observation("quake.usgs", "q1", "fp-q1", 50, now)), true); err != nil {
		t.Fatalf("seed other layer: %v", err)
	}
	if _, err := store.Apply(ctx, batchOf("sigmet.intl", now,
		observation("sigmet.intl", "a", "fp-a", 60, now),
		observation("sigmet.intl", "b", "fp-b", 60, now)), true); err != nil {
		t.Fatalf("seed layer: %v", err)
	}

	delta, err := store.Apply(ctx, batchOf("sigmet.intl", now,
		observation("sigmet.intl", "a", "fp-a", 60, now)), true)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if delta.Removed != 1 {
		t.Errorf("Removed = %d, want 1", delta.Removed)
	}

	// The first feed to refresh must not wipe every other layer on the map.
	others, err := store.ListLayer(ctx, "quake.usgs", LayerQuery{Now: now})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(others) != 1 {
		t.Fatalf("other layer has %d observations, want 1", len(others))
	}
}

func TestPostgresStoreListLayerFiltersExpiryAndViewport(t *testing.T) {
	ctx := context.Background()
	store := NewPostgresStore(testPool(t))
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

	stale := observation("sigmet.intl", "old", "fp-old", 60, now.Add(-4*time.Hour))
	stale.ExpiresAt = now.Add(-time.Hour)
	near := observation("sigmet.intl", "near", "fp-near", 60, now)
	far := observation("sigmet.intl", "far", "fp-far", 80, now)
	far.BBox = BBox{MinLon: 100, MinLat: 40, MaxLon: 110, MaxLat: 50}

	if _, err := store.Apply(ctx, batchOf("sigmet.intl", now, stale, near, far), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	live, err := store.ListLayer(ctx, "sigmet.intl", LayerQuery{Now: now})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(live) != 2 {
		t.Errorf("got %d live observations, want 2", len(live))
	}

	viewport := &BBox{MinLon: -10, MinLat: -10, MaxLon: 10, MaxLat: 10}
	inView, err := store.ListLayer(ctx, "sigmet.intl", LayerQuery{Now: now, BBox: viewport})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(inView) != 1 || inView[0].SourceID != "near" {
		t.Errorf("viewport query returned %+v, want only near", inView)
	}
}

// TestPostgresStoreRoundTripsEveryField guards the mapping between the struct
// and twenty-odd columns, where a forgotten Scan target is silently a zero
// value rather than a compile error.
func TestPostgresStoreRoundTripsEveryField(t *testing.T) {
	ctx := context.Background()
	store := NewPostgresStore(testPool(t))
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

	want := Observation{
		LayerID:       "sigmet.intl",
		SourceID:      "round-trip",
		Fingerprint:   "fp",
		Category:      CategoryHazard,
		Severity:      SeveritySevere,
		SeverityScore: 90,
		Headline:      "AMBAE VA — NFFF NADI",
		Summary:       "raw bulletin text",
		Link:          "https://aviationweather.gov/data/isigmet/",
		Language:      "en",
		CountryISO2:   "FJ",
		Geometry:      json.RawMessage(`{"type":"Point","coordinates":[178,-17]}`),
		BBox:          BBox{MinLon: 178, MinLat: -17, MaxLon: 178, MaxLat: -17},
		Metrics:       map[string]float64{"top_ft": 45000},
		Attributes:    map[string]string{"hazard": "VA", "icao": "NFFN"},
		ValidFrom:     now.Add(-time.Hour),
		ValidTo:       now.Add(time.Hour),
		ObservedAt:    now,
		ExpiresAt:     now.Add(time.Hour),
	}

	if _, err := store.Apply(ctx, batchOf("sigmet.intl", now, want), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got, err := store.ListLayer(ctx, "sigmet.intl", LayerQuery{Now: now})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d observations, want 1", len(got))
	}

	stored := got[0]
	if stored.Headline != want.Headline || stored.Summary != want.Summary {
		t.Errorf("text fields = %q / %q", stored.Headline, stored.Summary)
	}
	if stored.Severity != want.Severity || stored.SeverityScore != want.SeverityScore {
		t.Errorf("severity = %q / %d", stored.Severity, stored.SeverityScore)
	}
	if stored.Language != want.Language || stored.CountryISO2 != want.CountryISO2 {
		t.Errorf("language/country = %q / %q", stored.Language, stored.CountryISO2)
	}
	if stored.Link != want.Link {
		t.Errorf("link = %q", stored.Link)
	}
	if stored.BBox != want.BBox {
		t.Errorf("bbox = %+v", stored.BBox)
	}
	if stored.Metrics["top_ft"] != 45000 {
		t.Errorf("metrics = %+v", stored.Metrics)
	}
	if stored.Attributes["hazard"] != "VA" || stored.Attributes["icao"] != "NFFN" {
		t.Errorf("attributes = %+v", stored.Attributes)
	}
	if !stored.ValidFrom.Equal(want.ValidFrom) || !stored.ValidTo.Equal(want.ValidTo) {
		t.Errorf("validity = %s..%s", stored.ValidFrom, stored.ValidTo)
	}
	if !stored.ObservedAt.Equal(want.ObservedAt) {
		t.Errorf("observedAt = %s", stored.ObservedAt)
	}
	var geometry map[string]any
	if err := json.Unmarshal(stored.Geometry, &geometry); err != nil {
		t.Fatalf("geometry did not round-trip as JSON: %v", err)
	}
	if geometry["type"] != "Point" {
		t.Errorf("geometry type = %v", geometry["type"])
	}
}

// TestPostgresStoreHealthRoundTrip runs the same contract the memory store is
// held to, so the two cannot drift.
func TestPostgresStoreHealthRoundTrip(t *testing.T) {
	assertHealthContract(t, NewPostgresStore(testPool(t)))
}

func TestPostgresStoreReapDeletesOnlyExpiredObservations(t *testing.T) {
	ctx := context.Background()
	store := NewPostgresStore(testPool(t))
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	stale := observation("sigmet.intl", "old", "fp-old", 60, now.Add(-4*time.Hour))
	stale.ExpiresAt = now.Add(-time.Hour)
	live := observation("sigmet.intl", "new", "fp-new", 60, now)

	if _, err := store.Apply(ctx, batchOf("sigmet.intl", now, stale, live), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	removed, err := store.Reap(ctx, now, time.Time{})
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if removed != 1 {
		t.Errorf("Reap removed %d rows, want 1", removed)
	}

	// Without a reaper the table grows without bound; reaping too eagerly would
	// blank the map. Only the lapsed row goes.
	remaining, err := store.ListLayer(ctx, "sigmet.intl", LayerQuery{Now: now})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(remaining) != 1 || remaining[0].SourceID != "new" {
		t.Errorf("remaining = %+v, want only new", remaining)
	}
}

func TestPostgresStoreReapEnforcesRetention(t *testing.T) {
	assertRetentionContract(t, NewPostgresStore(testPool(t)))
}

// TestPostgresStoreNewsPagingMatchesTheContract runs the same paging behaviour
// the memory store is held to, against real SQL. Keyset paging is exactly the
// kind of thing that works in a map and breaks in a WHERE clause.
func TestPostgresStoreNewsPagingMatchesTheContract(t *testing.T) {
	assertNewsContract(t, NewPostgresStore(testPool(t)))
}

func TestPostgresStoreNewsFiltersAndExcludesExpired(t *testing.T) {
	ctx := context.Background()
	store := NewPostgresStore(testPool(t))
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	english := newsItem("en1", "In English", now)
	english.Language, english.CountryISO2 = "en", "US"
	french := newsItem("fr1", "En francais", now.Add(-time.Minute))
	french.Language, french.CountryISO2 = "fr", "FR"
	stale := newsItem("old", "Yesterday", now.Add(-72*time.Hour))
	stale.ExpiresAt = now.Add(-time.Hour)

	if _, err := store.Apply(ctx, Batch{
		LayerID: "news.gdelt", Observations: []Observation{english, french, stale}, ObservedAt: now,
	}, false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	all, err := store.ListNews(ctx, NewsQuery{Now: now, Limit: 50})
	if err != nil {
		t.Fatalf("ListNews: %v", err)
	}
	if len(all.Items) != 2 {
		t.Errorf("got %d live items, want 2", len(all.Items))
	}

	// An empty filter must mean "no constraint" rather than "match nothing",
	// which is the easy mistake when passing an array into SQL.
	filtered, err := store.ListNews(ctx, NewsQuery{Now: now, Limit: 50, Languages: []string{"fr"}})
	if err != nil {
		t.Fatalf("ListNews filtered: %v", err)
	}
	if len(filtered.Items) != 1 || filtered.Items[0].SourceID != "fr1" {
		t.Errorf("language filter returned %+v", filtered.Items)
	}
}

func TestPostgresStorePlaceContract(t *testing.T) {
	assertPlaceContract(t, NewPostgresStore(testPool(t)))
}

func TestPostgresStoreReplacePlacesIsWholesale(t *testing.T) {
	assertReplaceIsWholesale(t, NewPostgresStore(testPool(t)))
}
