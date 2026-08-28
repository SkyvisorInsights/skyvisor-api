package services

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

type stubCollector struct{ descriptor situation.Descriptor }

func (s stubCollector) Descriptor() situation.Descriptor { return s.descriptor }

func (s stubCollector) Collect(context.Context, situation.State) (situation.Batch, error) {
	return situation.Batch{LayerID: s.descriptor.LayerID}, nil
}

func layer(layerID string, plan domain.Plan, available bool) stubCollector {
	return stubCollector{descriptor: situation.Descriptor{
		LayerID: layerID, Label: layerID,
		Category: situation.CategoryHazard, Kind: situation.KindMap,
		Geometry: situation.GeometryPolygon, Provider: "test",
		Interval: 5 * time.Minute, MinPlan: plan, Available: available,
		Attribution: "Test Provider", Licence: "public-domain",
	}}
}

func situationFixture(t *testing.T) (*Situation, time.Time) {
	t.Helper()
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

	store := situation.NewMemoryStore()
	registry := situation.NewRegistry(
		layer("sigmet.intl", domain.PlanFree, true),
		layer("fire.firms", domain.PlanPro, true),
		layer("notam.faa", domain.PlanBusiness, false),
	)

	seed := situation.Observation{
		LayerID: "sigmet.intl", SourceID: "a", Fingerprint: "fp-a",
		Category: situation.CategoryHazard, Severity: situation.SeveritySevere,
		SeverityScore: 90, Headline: "AMBAE VA",
		Geometry:   json.RawMessage(`{"type":"Point","coordinates":[178,-17]}`),
		BBox:       situation.BBox{MinLon: 178, MinLat: -17, MaxLon: 178, MaxLat: -17},
		Attributes: map[string]string{"hazard": "VA"},
		ObservedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if _, err := store.Apply(context.Background(), situation.Batch{
		LayerID: "sigmet.intl", Observations: []situation.Observation{seed}, ObservedAt: now,
	}, false); err != nil {
		t.Fatalf("seed store: %v", err)
	}

	service := NewSituation(registry, store)
	service.now = func() time.Time { return now }
	return service, now
}

func TestSituationCatalogMarksEntitlementAndAvailability(t *testing.T) {
	service, _ := situationFixture(t)

	layers, err := service.Catalog(context.Background(), domain.PlanFree)
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if len(layers) != 3 {
		t.Fatalf("got %d layers, want 3", len(layers))
	}

	indexed := make(map[string]domain.SituationLayer, len(layers))
	for _, entry := range layers {
		indexed[entry.ID] = entry
	}

	if !indexed["sigmet.intl"].Entitled {
		t.Error("sigmet.intl is not entitled on Free")
	}
	if indexed["fire.firms"].Entitled {
		t.Error("fire.firms is entitled on Free")
	}
	if indexed["notam.faa"].Available {
		t.Error("notam.faa reports available with no credential")
	}
	// Every catalog entry carries its terms, because whatever renders the data
	// is obliged to render the credit with it.
	for _, entry := range layers {
		if entry.Attribution == "" || entry.Licence == "" {
			t.Errorf("layer %s is missing attribution or licence", entry.ID)
		}
	}
	if indexed["sigmet.intl"].Count != 1 {
		t.Errorf("sigmet.intl count = %d, want 1", indexed["sigmet.intl"].Count)
	}
}

func TestSituationLayerGeoJSONReturnsAFeatureCollection(t *testing.T) {
	service, _ := situationFixture(t)

	body, err := service.LayerGeoJSON(context.Background(), domain.PlanFree, "sigmet.intl", situation.LayerQuery{})
	if err != nil {
		t.Fatalf("LayerGeoJSON: %v", err)
	}

	var collection struct {
		Type     string `json:"type"`
		Features []struct {
			Type       string          `json:"type"`
			Geometry   json.RawMessage `json:"geometry"`
			Properties map[string]any  `json:"properties"`
		} `json:"features"`
	}
	if err := json.Unmarshal(body, &collection); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if collection.Type != "FeatureCollection" {
		t.Errorf("type = %q", collection.Type)
	}
	if len(collection.Features) != 1 {
		t.Fatalf("got %d features, want 1", len(collection.Features))
	}

	feature := collection.Features[0]
	if feature.Type != "Feature" {
		t.Errorf("feature type = %q", feature.Type)
	}
	// One request can back several MapLibre sources, so each feature has to say
	// which layer it belongs to.
	if feature.Properties["layer"] != "sigmet.intl" {
		t.Errorf("properties.layer = %v", feature.Properties["layer"])
	}
	if feature.Properties["severity"] != "severe" {
		t.Errorf("properties.severity = %v", feature.Properties["severity"])
	}
	if feature.Properties["headline"] != "AMBAE VA" {
		t.Errorf("properties.headline = %v", feature.Properties["headline"])
	}
}

func TestSituationLayerGeoJSONRejectsAnUnknownLayer(t *testing.T) {
	service, _ := situationFixture(t)

	_, err := service.LayerGeoJSON(context.Background(), domain.PlanBusiness, "does.not.exist", situation.LayerQuery{})
	if !errors.Is(err, ErrUnknownSituationLayer) {
		t.Fatalf("err = %v, want ErrUnknownSituationLayer", err)
	}
}

func TestSituationLayerGeoJSONRejectsAGatedLayer(t *testing.T) {
	service, _ := situationFixture(t)

	// The gate lives here rather than in the handler or the template, so it
	// cannot be walked around by calling the API directly.
	_, err := service.LayerGeoJSON(context.Background(), domain.PlanFree, "fire.firms", situation.LayerQuery{})
	if !errors.Is(err, ErrSituationLayerRequiresUpgrade) {
		t.Fatalf("err = %v, want ErrSituationLayerRequiresUpgrade", err)
	}
}

func TestSituationLayerGeoJSONClampsHistoryToThePlanWindow(t *testing.T) {
	service, now := situationFixture(t)

	// A Free caller asking for a month of history gets the Free window, not an
	// error: the request is reasonable, the answer is just narrower.
	query := situation.LayerQuery{Since: now.Add(-30 * 24 * time.Hour)}
	clamped := service.clampQuery(domain.PlanFree, query)

	want := now.Add(-situation.HistoryWindow(domain.PlanFree))
	if !clamped.Since.Equal(want) {
		t.Errorf("Since = %s, want %s", clamped.Since, want)
	}

	// A narrower request than the plan allows is honoured as asked.
	narrow := situation.LayerQuery{Since: now.Add(-time.Hour)}
	if got := service.clampQuery(domain.PlanBusiness, narrow).Since; !got.Equal(narrow.Since) {
		t.Errorf("Since = %s, want %s", got, narrow.Since)
	}
}

func TestSituationLayerGeoJSONIsEmptyButValidWhenNothingMatches(t *testing.T) {
	service, _ := situationFixture(t)

	viewport := &situation.BBox{MinLon: -10, MinLat: -10, MaxLon: 10, MaxLat: 10}
	body, err := service.LayerGeoJSON(context.Background(), domain.PlanFree, "sigmet.intl",
		situation.LayerQuery{BBox: viewport})
	if err != nil {
		t.Fatalf("LayerGeoJSON: %v", err)
	}

	// MapLibre treats a null features array as a parse error and drops the
	// source silently, so an empty result must still be a valid, empty
	// FeatureCollection.
	var collection struct {
		Type     string            `json:"type"`
		Features []json.RawMessage `json:"features"`
	}
	if err := json.Unmarshal(body, &collection); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if collection.Type != "FeatureCollection" {
		t.Errorf("type = %q", collection.Type)
	}
	if collection.Features == nil {
		t.Error("features is null, want an empty array")
	}
	if len(collection.Features) != 0 {
		t.Errorf("got %d features, want 0", len(collection.Features))
	}
}

func TestSituationCatalogReportsFreshnessFromTheLastSuccessfulPoll(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	store := situation.NewMemoryStore()
	registry := situation.NewRegistry(layer("sigmet.intl", domain.PlanFree, true))

	// A layer whose upstream has been failing for an hour still holds valid
	// observations. Reading freshness off the observations would call it fresh;
	// it is the poll that has gone stale, and that is what an operator needs to
	// see.
	if err := store.SaveHealth(ctx, situation.SourceHealth{
		LayerID:             "sigmet.intl",
		LastFetchedAt:       now.Add(-time.Minute),
		LastSuccessAt:       now.Add(-time.Hour),
		LastError:           "unexpected status 502",
		ConsecutiveFailures: 7,
		ObservationCount:    141,
	}); err != nil {
		t.Fatalf("SaveHealth: %v", err)
	}

	service := NewSituation(registry, store)
	service.now = func() time.Time { return now }

	layers, err := service.Catalog(ctx, domain.PlanFree)
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if len(layers) != 1 {
		t.Fatalf("got %d layers, want 1", len(layers))
	}

	freshness := layers[0].Freshness
	if freshness == nil {
		t.Fatal("Freshness is nil")
	}
	if freshness.Status != "stale" {
		t.Errorf("Status = %q, want stale", freshness.Status)
	}
	if !freshness.ObservedAt.Equal(now.Add(-time.Hour)) {
		t.Errorf("ObservedAt = %s, want the last successful poll", freshness.ObservedAt)
	}
}

func TestSituationCatalogReportsUnknownFreshnessBeforeTheFirstPoll(t *testing.T) {
	service, _ := situationFixture(t)

	layers, err := service.Catalog(context.Background(), domain.PlanFree)
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}

	for _, entry := range layers {
		if entry.ID != "sigmet.intl" {
			continue
		}
		// The fixture seeds observations directly without recording a poll, so
		// this is the never-polled case. Claiming freshness would be a lie.
		if entry.Freshness == nil {
			t.Fatal("Freshness is nil")
		}
		if entry.Freshness.Status != "unknown" {
			t.Errorf("Status = %q, want unknown", entry.Freshness.Status)
		}
	}
}

func newsFixture(t *testing.T) (*Situation, time.Time) {
	t.Helper()
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	store := situation.NewMemoryStore()
	registry := situation.NewRegistry(
		newsLayer("news.gdelt", domain.PlanFree),
		layer("sigmet.intl", domain.PlanFree, true),
	)

	items := []situation.Observation{
		{
			LayerID: "news.gdelt", SourceID: "a", Fingerprint: "fp-a",
			Category: situation.CategoryNews, Severity: situation.SeverityInfo, SeverityScore: 10,
			Headline: "Newest story", Link: "https://example.test/a",
			Language: "en", CountryISO2: "US",
			Attributes: map[string]string{"domain": "example.test", "language_name": "English"},
			ObservedAt: now, ExpiresAt: now.Add(48 * time.Hour),
		},
		{
			LayerID: "news.gdelt", SourceID: "b", Fingerprint: "fp-b",
			Category: situation.CategoryNews, Severity: situation.SeverityInfo, SeverityScore: 10,
			Headline: "Older story", Link: "https://example.test/b",
			Language: "fr", CountryISO2: "FR",
			ObservedAt: now.Add(-time.Hour), ExpiresAt: now.Add(47 * time.Hour),
		},
	}
	if _, err := store.Apply(context.Background(), situation.Batch{
		LayerID: "news.gdelt", Observations: items, ObservedAt: now,
	}, false); err != nil {
		t.Fatalf("seed: %v", err)
	}

	service := NewSituation(registry, store)
	service.now = func() time.Time { return now }
	return service, now
}

func newsLayer(layerID string, plan domain.Plan) stubCollector {
	return stubCollector{descriptor: situation.Descriptor{
		LayerID: layerID, Label: layerID,
		Category: situation.CategoryNews, Kind: situation.KindNews,
		Geometry: situation.GeometryNone, Provider: "gdeltproject.org",
		Interval: 10 * time.Minute, MinPlan: plan, Available: true,
		Attribution: "The GDELT Project", Licence: "CC-BY-NC-SA-4.0",
	}}
}

func TestSituationNewsReturnsNewestFirst(t *testing.T) {
	service, _ := newsFixture(t)

	page, err := service.News(context.Background(), domain.PlanFree, situation.NewsQuery{Limit: 10})
	if err != nil {
		t.Fatalf("News: %v", err)
	}
	if len(page.Data) != 2 {
		t.Fatalf("got %d items, want 2", len(page.Data))
	}
	if page.Data[0].Headline != "Newest story" {
		t.Errorf("first item = %q", page.Data[0].Headline)
	}
	// The rail credits its source per item: GDELT's licence requires
	// attribution wherever the content appears.
	if page.Data[0].Attribution != "The GDELT Project" {
		t.Errorf("Attribution = %q", page.Data[0].Attribution)
	}
}

func TestSituationNewsIsAvailableOnEveryPlan(t *testing.T) {
	service, _ := newsFixture(t)

	// GDELT is CC-BY-NC-SA 4.0, which forbids commercial use. Gating it behind
	// a paid plan would be selling it, so every plan must see the same rail.
	// This is a licence constraint, not a product decision.
	var counts []int
	for _, plan := range []domain.Plan{domain.PlanFree, domain.PlanPro, domain.PlanBusiness} {
		page, err := service.News(context.Background(), plan, situation.NewsQuery{Limit: 10})
		if err != nil {
			t.Fatalf("News on %s: %v", plan, err)
		}
		counts = append(counts, len(page.Data))
	}
	if counts[0] != counts[1] || counts[1] != counts[2] {
		t.Errorf("item counts differ by plan: %v", counts)
	}
	if counts[0] == 0 {
		t.Error("the rail is empty on every plan")
	}
}

func TestSituationNewsPagesWithACursor(t *testing.T) {
	service, _ := newsFixture(t)

	first, err := service.News(context.Background(), domain.PlanFree, situation.NewsQuery{Limit: 1})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(first.Data) != 1 || first.NextCursor == "" {
		t.Fatalf("first page = %d items, cursor %q", len(first.Data), first.NextCursor)
	}

	second, err := service.News(context.Background(), domain.PlanFree,
		situation.NewsQuery{Limit: 1, Cursor: first.NextCursor})
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if len(second.Data) != 1 {
		t.Fatalf("second page = %d items", len(second.Data))
	}
	if second.Data[0].ID == first.Data[0].ID {
		t.Error("the second page repeated the first item")
	}
	// Two items, one per page: the feed ends here and offering a cursor would
	// make a client fetch an empty page to find that out.
	if second.NextCursor != "" {
		t.Errorf("NextCursor = %q at the end of the feed", second.NextCursor)
	}
}

func TestSituationNewsRejectsAMalformedCursor(t *testing.T) {
	service, _ := newsFixture(t)

	_, err := service.News(context.Background(), domain.PlanFree,
		situation.NewsQuery{Limit: 10, Cursor: "nonsense"})
	if !errors.Is(err, situation.ErrInvalidCursor) {
		t.Fatalf("err = %v, want ErrInvalidCursor", err)
	}
}

// TestSituationTierTable is the whole entitlement promise in one place: exactly
// which layers each plan sees, and how far back it may read.
//
// A table rather than three separate tests because the interesting property is
// the relationship between the rows — that each tier is a superset of the one
// below, and that nothing is silently unreachable.
func TestSituationTierTable(t *testing.T) {
	registry := situation.NewRegistry(
		layer("sigmet.intl", domain.PlanFree, true),
		layer("quake.usgs.m45", domain.PlanFree, true),
		newsLayer("news.gdelt", domain.PlanFree),
		layer("quake.usgs.m25", domain.PlanPro, true),
		layer("fire.firms", domain.PlanPro, true),
		layer("notam.faa", domain.PlanBusiness, true),
	)
	service := NewSituation(registry, situation.NewMemoryStore())

	cases := []struct {
		plan    domain.Plan
		visible []string
		history time.Duration
	}{
		{
			plan:    domain.PlanFree,
			visible: []string{"news.gdelt", "quake.usgs.m45", "sigmet.intl"},
			history: domain.FreeSituationHistoryHours * time.Hour,
		},
		{
			plan: domain.PlanPro,
			visible: []string{
				"fire.firms", "news.gdelt", "quake.usgs.m25",
				"quake.usgs.m45", "sigmet.intl",
			},
			history: domain.ProSituationHistoryHours * time.Hour,
		},
		{
			plan: domain.PlanBusiness,
			visible: []string{
				"fire.firms", "news.gdelt", "notam.faa", "quake.usgs.m25",
				"quake.usgs.m45", "sigmet.intl",
			},
			history: domain.BusinessSituationHistoryHours * time.Hour,
		},
	}

	for _, want := range cases {
		t.Run(string(want.plan), func(t *testing.T) {
			layers, err := service.Catalog(context.Background(), want.plan)
			if err != nil {
				t.Fatalf("Catalog: %v", err)
			}

			var entitled []string
			for _, entry := range layers {
				if entry.Entitled {
					entitled = append(entitled, entry.ID)
				}
			}
			sort.Strings(entitled)

			if !slices.Equal(entitled, want.visible) {
				t.Errorf("entitled layers = %v, want %v", entitled, want.visible)
			}

			// Every layer stays listed regardless of plan, so the rail can
			// offer an upgrade rather than hiding a capability.
			if len(layers) != 6 {
				t.Errorf("catalogue lists %d layers, want all 6 on every plan", len(layers))
			}

			if got := situation.HistoryWindow(want.plan); got != want.history {
				t.Errorf("history = %s, want %s", got, want.history)
			}
		})
	}
}

func TestSituationTiersAreCumulative(t *testing.T) {
	registry := situation.NewRegistry(
		layer("free.one", domain.PlanFree, true),
		layer("pro.one", domain.PlanPro, true),
		layer("business.one", domain.PlanBusiness, true),
	)
	service := NewSituation(registry, situation.NewMemoryStore())

	entitledFor := func(plan domain.Plan) map[string]bool {
		layers, err := service.Catalog(context.Background(), plan)
		if err != nil {
			t.Fatalf("Catalog: %v", err)
		}
		out := map[string]bool{}
		for _, entry := range layers {
			if entry.Entitled {
				out[entry.ID] = true
			}
		}
		return out
	}

	free, pro, business := entitledFor(domain.PlanFree), entitledFor(domain.PlanPro), entitledFor(domain.PlanBusiness)

	// Upgrading must never take something away. Easy to break by writing a
	// gate as equality rather than a threshold.
	for id := range free {
		if !pro[id] {
			t.Errorf("Pro lost %q that Free had", id)
		}
	}
	for id := range pro {
		if !business[id] {
			t.Errorf("Business lost %q that Pro had", id)
		}
	}
}
