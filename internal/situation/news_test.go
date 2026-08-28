package situation

import (
	"context"
	"testing"
	"time"
)

func newsItem(sourceID, headline string, observedAt time.Time) Observation {
	return Observation{
		LayerID: "news.gdelt", SourceID: sourceID, Fingerprint: "fp-" + sourceID,
		Category: CategoryNews, Severity: SeverityInfo, SeverityScore: 10,
		Headline: headline, Link: "https://example.test/" + sourceID,
		ObservedAt: observedAt, ExpiresAt: observedAt.Add(48 * time.Hour),
	}
}

func TestMemoryStoreListNewsPagesWithoutGapsOrRepeats(t *testing.T) {
	assertNewsContract(t, NewMemoryStore())
}

// assertNewsContract holds every Store to the same paging behaviour, so the
// memory store used in unit tests cannot drift from the one in production.
func assertNewsContract(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	// Deliberately includes a tie: GDELT stamps articles to the quarter hour,
	// so many stories share a timestamp exactly. Ordering by time alone would
	// let a page boundary land inside a tie and either skip or repeat rows.
	items := []Observation{
		newsItem("a", "Newest", now),
		newsItem("b", "Tied with c", now.Add(-time.Hour)),
		newsItem("c", "Tied with b", now.Add(-time.Hour)),
		newsItem("d", "Older", now.Add(-2*time.Hour)),
		newsItem("e", "Oldest", now.Add(-3*time.Hour)),
	}
	if _, err := store.Apply(ctx, Batch{
		LayerID: "news.gdelt", Observations: items, ObservedAt: now,
	}, false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	var collected []string
	cursor := ""
	for page := 0; page < 10; page++ {
		result, err := store.ListNews(ctx, NewsQuery{Now: now, Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatalf("ListNews page %d: %v", page, err)
		}
		for _, observation := range result.Items {
			collected = append(collected, observation.SourceID)
		}
		if result.NextCursor == "" {
			break
		}
		cursor = result.NextCursor
	}

	if len(collected) != 5 {
		t.Fatalf("paged %d items %v, want 5", len(collected), collected)
	}
	seen := map[string]struct{}{}
	for _, id := range collected {
		if _, repeat := seen[id]; repeat {
			t.Fatalf("item %q appeared twice across pages: %v", id, collected)
		}
		seen[id] = struct{}{}
	}
	// Newest first: the rail is read top-down.
	if collected[0] != "a" {
		t.Errorf("first item = %q, want the newest", collected[0])
	}
	if collected[len(collected)-1] != "e" {
		t.Errorf("last item = %q, want the oldest", collected[len(collected)-1])
	}
}

func TestListNewsExcludesExpiredAndNonNewsRows(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	stale := newsItem("stale", "Yesterday", now.Add(-72*time.Hour))
	stale.ExpiresAt = now.Add(-time.Hour)
	live := newsItem("live", "Today", now)

	hazard := Observation{
		LayerID: "sigmet.intl", SourceID: "h1", Fingerprint: "fp-h1",
		Category: CategoryHazard, Severity: SeverityWarning, SeverityScore: 60,
		Headline: "A SIGMET", ObservedAt: now, ExpiresAt: now.Add(time.Hour),
	}

	if _, err := store.Apply(ctx, Batch{
		LayerID: "news.gdelt", Observations: []Observation{stale, live}, ObservedAt: now,
	}, false); err != nil {
		t.Fatalf("Apply news: %v", err)
	}
	if _, err := store.Apply(ctx, Batch{
		LayerID: "sigmet.intl", Observations: []Observation{hazard}, ObservedAt: now,
	}, false); err != nil {
		t.Fatalf("Apply hazard: %v", err)
	}

	result, err := store.ListNews(ctx, NewsQuery{Now: now, Limit: 50})
	if err != nil {
		t.Fatalf("ListNews: %v", err)
	}
	// The rail is news. A hazard polygon has no headline worth reading and
	// belongs on the map.
	if len(result.Items) != 1 || result.Items[0].SourceID != "live" {
		t.Errorf("got %+v, want only the live news item", result.Items)
	}
}

func TestListNewsFiltersByLanguageAndCountry(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	english := newsItem("en1", "In English", now)
	english.Language, english.CountryISO2 = "en", "US"
	french := newsItem("fr1", "En francais", now.Add(-time.Minute))
	french.Language, french.CountryISO2 = "fr", "FR"

	if _, err := store.Apply(ctx, Batch{
		LayerID: "news.gdelt", Observations: []Observation{english, french}, ObservedAt: now,
	}, false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// The feed is deliberately multilingual — twenty languages in a
	// seventy-five article sample — so filtering is what makes it readable.
	byLanguage, err := store.ListNews(ctx, NewsQuery{Now: now, Limit: 50, Languages: []string{"fr"}})
	if err != nil {
		t.Fatalf("ListNews by language: %v", err)
	}
	if len(byLanguage.Items) != 1 || byLanguage.Items[0].SourceID != "fr1" {
		t.Errorf("language filter returned %+v", byLanguage.Items)
	}

	byCountry, err := store.ListNews(ctx, NewsQuery{Now: now, Limit: 50, Countries: []string{"US"}})
	if err != nil {
		t.Fatalf("ListNews by country: %v", err)
	}
	if len(byCountry.Items) != 1 || byCountry.Items[0].SourceID != "en1" {
		t.Errorf("country filter returned %+v", byCountry.Items)
	}
}

func TestListNewsRejectsAMalformedCursor(t *testing.T) {
	// Cursors travel in a URL, so they will be truncated, retyped and shared.
	// Silently restarting from the top would look like the feed had reset.
	if _, err := NewMemoryStore().ListNews(context.Background(), NewsQuery{
		Now: time.Now().UTC(), Limit: 10, Cursor: "not-a-real-cursor",
	}); err == nil {
		t.Fatal("a malformed cursor was accepted")
	}
}
