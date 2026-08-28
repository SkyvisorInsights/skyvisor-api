package feeds

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

func TestParseUSGSMapsFeaturesToPointObservations(t *testing.T) {
	observations, err := parseUSGS(loadFixture(t, "usgs.json"))
	if err != nil {
		t.Fatalf("parseUSGS: %v", err)
	}
	if len(observations) != 45 {
		t.Fatalf("got %d observations, want 45", len(observations))
	}

	first := observations[0]
	if first.LayerID != USGSDetailedLayerID {
		t.Errorf("LayerID = %q", first.LayerID)
	}
	if first.Category != situation.CategorySeismic {
		t.Errorf("Category = %q", first.Category)
	}
	if first.Provenance.Provider != "earthquake.usgs.gov" {
		t.Errorf("provider = %q", first.Provenance.Provider)
	}

	var geometry struct {
		Type        string    `json:"type"`
		Coordinates []float64 `json:"coordinates"`
	}
	if err := json.Unmarshal(first.Geometry, &geometry); err != nil {
		t.Fatalf("unmarshal geometry: %v", err)
	}
	if geometry.Type != "Point" {
		t.Errorf("geometry type = %q", geometry.Type)
	}
	// USGS positions carry depth as a third ordinate. It must survive as a
	// metric rather than being silently dropped or mistaken for an altitude.
	if len(geometry.Coordinates) < 2 {
		t.Fatalf("got %d coordinates, want at least 2", len(geometry.Coordinates))
	}
}

func TestParseUSGSReadsEpochMilliseconds(t *testing.T) {
	observations, err := parseUSGS(loadFixture(t, "usgs.json"))
	if err != nil {
		t.Fatalf("parseUSGS: %v", err)
	}

	// USGS sends milliseconds where aviationweather sends seconds. Reading the
	// wrong unit puts every quake in 1970 or in the year 58000, and because a
	// zero or absurd time sorts to one end of the rail it reads as a ranking
	// bug rather than a parsing one.
	for index, observation := range observations {
		if observation.ObservedAt.Year() < 2020 || observation.ObservedAt.Year() > 2100 {
			t.Fatalf("observation %d ObservedAt = %s, outside any plausible range",
				index, observation.ObservedAt)
		}
		if observation.ObservedAt.Location() != time.UTC {
			t.Fatalf("observation %d is not UTC: %s", index, observation.ObservedAt.Location())
		}
	}
}

func TestParseUSGSCarriesMagnitudeAndDepthAsMetrics(t *testing.T) {
	observations, err := parseUSGS(loadFixture(t, "usgs.json"))
	if err != nil {
		t.Fatalf("parseUSGS: %v", err)
	}

	for index, observation := range observations {
		magnitude, ok := observation.Metrics["magnitude"]
		if !ok {
			t.Fatalf("observation %d has no magnitude metric", index)
		}
		if magnitude < 0 || magnitude > 10 {
			t.Fatalf("observation %d magnitude = %v, outside any plausible range", index, magnitude)
		}
		// The map sizes circles by this, so a missing depth is a silently
		// undersized marker rather than an error.
		if _, ok := observation.Metrics["depth_km"]; !ok {
			t.Fatalf("observation %d has no depth_km metric", index)
		}
	}
}

func TestParseUSGSGradesSeverityByMagnitude(t *testing.T) {
	observations, err := parseUSGS(loadFixture(t, "usgs.json"))
	if err != nil {
		t.Fatalf("parseUSGS: %v", err)
	}

	var strongest, weakest situation.Observation
	strongest, weakest = observations[0], observations[0]
	for _, observation := range observations {
		if observation.Metrics["magnitude"] > strongest.Metrics["magnitude"] {
			strongest = observation
		}
		if observation.Metrics["magnitude"] < weakest.Metrics["magnitude"] {
			weakest = observation
		}
	}

	// A magnitude 6 and a magnitude 2.5 must not read alike on the map. The
	// fixture spans 2.46 to 6.
	if strongest.SeverityScore <= weakest.SeverityScore {
		t.Errorf("strongest score %d is not above weakest %d",
			strongest.SeverityScore, weakest.SeverityScore)
	}
	for index, observation := range observations {
		if observation.SeverityScore < 1 || observation.SeverityScore > 100 {
			t.Fatalf("observation %d score = %d, want 1..100", index, observation.SeverityScore)
		}
	}
}

func TestParseUSGSSourceIDsAreUniqueAndStable(t *testing.T) {
	body := loadFixture(t, "usgs.json")
	first, err := parseUSGS(body)
	if err != nil {
		t.Fatalf("parseUSGS: %v", err)
	}
	second, err := parseUSGS(body)
	if err != nil {
		t.Fatalf("parseUSGS: %v", err)
	}

	seen := make(map[string]struct{}, len(first))
	for index, observation := range first {
		if observation.SourceID == "" {
			t.Fatalf("observation %d has an empty SourceID", index)
		}
		if _, clash := seen[observation.SourceID]; clash {
			t.Fatalf("duplicate SourceID %q", observation.SourceID)
		}
		seen[observation.SourceID] = struct{}{}

		// A quake is revised for hours after it happens, so an unstable
		// fingerprint would rewrite the whole feed on every poll.
		if observation.Fingerprint != second[index].Fingerprint {
			t.Fatalf("observation %d fingerprint changed between identical parses", index)
		}
	}
}

func TestParseUSGSLinksBackToTheEventPage(t *testing.T) {
	observations, err := parseUSGS(loadFixture(t, "usgs.json"))
	if err != nil {
		t.Fatalf("parseUSGS: %v", err)
	}

	for index, observation := range observations {
		// Clicking through to the authoritative page is the whole value of a
		// seismic marker; a headline alone cannot be acted on.
		if observation.Link == "" {
			t.Fatalf("observation %d has no link", index)
		}
		if observation.Headline == "" {
			t.Fatalf("observation %d has no headline", index)
		}
	}
}

func TestParseUSGSToleratesAMissingMagnitude(t *testing.T) {
	// USGS publishes events before the magnitude is computed, sending null.
	// Dropping the event would hide a live quake; defaulting it to zero would
	// rank it as harmless. It is kept, scored low, and marked.
	body := []byte(`{"features":[{
        "id":"pending1",
        "properties":{"mag":null,"place":"somewhere","time":1787905955971,"updated":1787905955971,
                      "url":"https://example.test/pending1","title":"M ? - somewhere","type":"earthquake"},
        "geometry":{"type":"Point","coordinates":[10.5,-3.25,7]}
    }]}`)

	observations, err := parseUSGS(body)
	if err != nil {
		t.Fatalf("parseUSGS: %v", err)
	}
	if len(observations) != 1 {
		t.Fatalf("got %d observations, want 1", len(observations))
	}
	if _, ok := observations[0].Metrics["magnitude"]; ok {
		t.Error("a null magnitude was recorded as a metric")
	}
	if observations[0].SeverityScore < 1 {
		t.Errorf("score = %d, want at least 1", observations[0].SeverityScore)
	}
}

func TestUSGSShipsAFreeAndAPaidLayer(t *testing.T) {
	notable := NewUSGSNotable("", "skyvisor-test/1.0").Descriptor()
	detailed := NewUSGSDetailed("", "skyvisor-test/1.0").Descriptor()

	// Two distinct layers, not one feed relabelled: they have different IDs and
	// therefore different rows, so a Free account keeps its quakes when a Pro
	// subscription lapses rather than watching the layer empty out.
	if notable.LayerID == detailed.LayerID {
		t.Fatalf("both layers use ID %q", notable.LayerID)
	}

	// Free sees the quakes people feel; Pro sees the full record. Gating the
	// only seismic layer entirely would leave Free with no earthquakes at all,
	// which is a worse product than a coarser one.
	if notable.MinPlan != domain.PlanFree {
		t.Errorf("significant layer MinPlan = %q, want free", notable.MinPlan)
	}
	if detailed.MinPlan != domain.PlanPro {
		t.Errorf("detailed layer MinPlan = %q, want pro", detailed.MinPlan)
	}

	if notable.Category != situation.CategorySeismic || detailed.Category != situation.CategorySeismic {
		t.Error("both layers should be seismic")
	}
	for _, descriptor := range []situation.Descriptor{notable, detailed} {
		if descriptor.Attribution == "" || descriptor.Licence == "" {
			t.Errorf("layer %q is missing its terms", descriptor.LayerID)
		}
	}
}

func TestUSGSLayersTagTheirOwnObservations(t *testing.T) {
	// The parser is shared, so the layer ID has to come from the collector.
	// Getting this wrong would have both feeds write to one layer and delete
	// each other's rows.
	observations, err := parseUSGSFor(USGSDetailedLayerID, "2.5_day", loadFixture(t, "usgs.json"))
	if err != nil {
		t.Fatalf("parseUSGSFor: %v", err)
	}
	for index, observation := range observations {
		if observation.LayerID != USGSDetailedLayerID {
			t.Fatalf("observation %d LayerID = %q", index, observation.LayerID)
		}
		if observation.Provenance.Product != "2.5_day" {
			t.Fatalf("observation %d product = %q", index, observation.Provenance.Product)
		}
	}
}

func TestUSGSLayersDoNotShareSourceIDs(t *testing.T) {
	body := loadFixture(t, "usgs.json")

	notable, err := parseUSGSFor(USGSNotableLayerID, "4.5_day", body)
	if err != nil {
		t.Fatalf("parseUSGSFor notable: %v", err)
	}
	detailed, err := parseUSGSFor(USGSDetailedLayerID, "2.5_day", body)
	if err != nil {
		t.Fatalf("parseUSGSFor detailed: %v", err)
	}

	// A significant quake appears in both feeds. The store keys on
	// (layer_id, source_id), so identical source IDs are fine — but the
	// fingerprints must differ by layer or the two collectors would fight over
	// one row, each overwriting the other every cycle.
	if notable[0].Fingerprint == detailed[0].Fingerprint {
		t.Error("the same event has one fingerprint across two layers")
	}
}
