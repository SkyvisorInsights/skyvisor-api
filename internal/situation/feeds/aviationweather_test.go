package feeds

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

// loadFixture returns the captured aviationweather.gov payload. Parsers are
// tested against a real recorded response because these feeds carry shapes the
// documentation does not mention.
func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return body
}

func TestParseISigmetMapsAreaToClosedPolygon(t *testing.T) {
	observations, err := parseISigmet(loadFixture(t, "isigmet.json"))
	if err != nil {
		t.Fatalf("parseISigmet: %v", err)
	}
	if len(observations) != 141 {
		t.Fatalf("got %d observations, want 141", len(observations))
	}

	var geometry struct {
		Type        string         `json:"type"`
		Coordinates [][][2]float64 `json:"coordinates"`
	}
	if err := json.Unmarshal(observations[0].Geometry, &geometry); err != nil {
		t.Fatalf("unmarshal geometry: %v", err)
	}
	if geometry.Type != "Polygon" {
		t.Errorf("geometry type = %q, want Polygon", geometry.Type)
	}
	if len(geometry.Coordinates) != 1 {
		t.Fatalf("got %d rings, want 1", len(geometry.Coordinates))
	}

	ring := geometry.Coordinates[0]
	if ring[0] != ring[len(ring)-1] {
		t.Errorf("ring is not closed: first %v, last %v", ring[0], ring[len(ring)-1])
	}
	// GeoJSON is [longitude, latitude]; the provider sends them named, and
	// transposing them is the classic way to put Senegal in the Indian Ocean.
	if got := ring[0]; got[0] != -20.015 || got[1] != 15.683 {
		t.Errorf("first coordinate = %v, want [-20.015 15.683]", got)
	}
}

func TestParseISigmetClosesOpenRings(t *testing.T) {
	observations, err := parseISigmet(loadFixture(t, "isigmet.json"))
	if err != nil {
		t.Fatalf("parseISigmet: %v", err)
	}

	// Roughly one SIGMET in seven arrives with an open ring. GeoJSON requires
	// linear rings to be closed, and an open one renders as a torn polygon
	// rather than failing, so this must hold for every observation.
	for _, observation := range observations {
		var geometry struct {
			Type        string          `json:"type"`
			Coordinates json.RawMessage `json:"coordinates"`
		}
		if err := json.Unmarshal(observation.Geometry, &geometry); err != nil {
			t.Fatalf("unmarshal geometry: %v", err)
		}
		if geometry.Type != "Polygon" {
			continue
		}
		var rings [][][2]float64
		if err := json.Unmarshal(geometry.Coordinates, &rings); err != nil {
			t.Fatalf("unmarshal rings: %v", err)
		}
		for _, ring := range rings {
			if ring[0] != ring[len(ring)-1] {
				t.Fatalf("open ring: first %v, last %v", ring[0], ring[len(ring)-1])
			}
		}
	}
}

func TestParseISigmetMapsDisjointAreasToMultiPolygon(t *testing.T) {
	observations, err := parseISigmet(loadFixture(t, "isigmet.json"))
	if err != nil {
		t.Fatalf("parseISigmet: %v", err)
	}

	// One record in the fixture has geom "AREAS" and carries three disjoint
	// areas. Each must become its own single-ring polygon; nesting them as
	// rings of one polygon would render the second and third as holes.
	var found int
	for _, observation := range observations {
		var geometry struct {
			Type        string           `json:"type"`
			Coordinates [][][][2]float64 `json:"coordinates"`
		}
		if err := json.Unmarshal(observation.Geometry, &geometry); err != nil {
			continue
		}
		if geometry.Type != "MultiPolygon" {
			continue
		}
		found++
		if len(geometry.Coordinates) != 3 {
			t.Errorf("got %d polygons, want 3", len(geometry.Coordinates))
		}
		for _, polygon := range geometry.Coordinates {
			if len(polygon) != 1 {
				t.Errorf("polygon has %d rings, want 1", len(polygon))
			}
		}
	}
	if found != 1 {
		t.Errorf("found %d MultiPolygon observations, want 1", found)
	}
}

func TestParseISigmetSourceIDsAreUnique(t *testing.T) {
	observations, err := parseISigmet(loadFixture(t, "isigmet.json"))
	if err != nil {
		t.Fatalf("parseISigmet: %v", err)
	}

	// The obvious key of issuing station plus series plus validity collides in
	// the live feed: three pairs share it. A colliding SourceID would silently
	// drop observations, because the store upserts on (layer_id, source_id).
	seen := make(map[string]int, len(observations))
	for index, observation := range observations {
		if observation.SourceID == "" {
			t.Fatalf("observation %d has an empty SourceID", index)
		}
		if first, ok := seen[observation.SourceID]; ok {
			t.Fatalf("SourceID %q used by observations %d and %d", observation.SourceID, first, index)
		}
		seen[observation.SourceID] = index
	}
}

func TestParseISigmetFingerprintIsStableAcrossParses(t *testing.T) {
	body := loadFixture(t, "isigmet.json")
	first, err := parseISigmet(body)
	if err != nil {
		t.Fatalf("parseISigmet: %v", err)
	}
	second, err := parseISigmet(body)
	if err != nil {
		t.Fatalf("parseISigmet: %v", err)
	}

	// An unstable fingerprint would rewrite every row on every poll, which
	// turns a 5-minute no-op refresh into 141 writes and a spurious SSE delta.
	for index := range first {
		if first[index].Fingerprint == "" {
			t.Fatalf("observation %d has an empty Fingerprint", index)
		}
		if first[index].Fingerprint != second[index].Fingerprint {
			t.Fatalf("observation %d fingerprint changed between identical parses", index)
		}
	}
}

func TestParseISigmetNormalisesValidityToUTC(t *testing.T) {
	observations, err := parseISigmet(loadFixture(t, "isigmet.json"))
	if err != nil {
		t.Fatalf("parseISigmet: %v", err)
	}

	// validTimeFrom/To are epoch seconds. A wrong unit or a zero value sorts to
	// the top of every rail forever and reads as a ranking bug, not a parse bug.
	first := observations[0]
	if got, want := first.ValidFrom.UTC(), time.Unix(1787560500, 0).UTC(); !got.Equal(want) {
		t.Errorf("ValidFrom = %s, want %s", got, want)
	}
	if got, want := first.ValidTo.UTC(), time.Unix(1787920500, 0).UTC(); !got.Equal(want) {
		t.Errorf("ValidTo = %s, want %s", got, want)
	}
	if got, want := first.ObservedAt.UTC(), time.Date(2026, 8, 24, 8, 35, 7, 35000000, time.UTC); !got.Equal(want) {
		t.Errorf("ObservedAt = %s, want %s", got, want)
	}

	for index, observation := range observations {
		if observation.ObservedAt.IsZero() {
			t.Fatalf("observation %d has a zero ObservedAt", index)
		}
		if observation.ValidFrom.IsZero() {
			t.Fatalf("observation %d has a zero ValidFrom", index)
		}
	}
}

func TestParseISigmetGradesSeverityByHazard(t *testing.T) {
	observations, err := parseISigmet(loadFixture(t, "isigmet.json"))
	if err != nil {
		t.Fatalf("parseISigmet: %v", err)
	}

	byHazard := make(map[string]situation.Observation, 8)
	for _, observation := range observations {
		byHazard[observation.Attributes["hazard"]] = observation
	}

	// A volcanic ash SIGMET closes airspace; embedded thunderstorms are routed
	// around. They must not share a severity band or the map is undifferentiated.
	volcanic, ok := byHazard["VA"]
	if !ok {
		t.Fatal("fixture has no VA hazard")
	}
	if volcanic.Severity != situation.SeveritySevere {
		t.Errorf("VA severity = %q, want %q", volcanic.Severity, situation.SeveritySevere)
	}

	turbulence, ok := byHazard["TURB"]
	if !ok {
		t.Fatal("fixture has no TURB hazard")
	}
	if turbulence.Severity == volcanic.Severity {
		t.Errorf("TURB and VA share severity %q", turbulence.Severity)
	}

	for index, observation := range observations {
		if observation.SeverityScore < 1 || observation.SeverityScore > 100 {
			t.Fatalf("observation %d SeverityScore = %d, want 1..100", index, observation.SeverityScore)
		}
	}
}

func TestParseISigmetSetsLayerCategoryAndProvenance(t *testing.T) {
	observations, err := parseISigmet(loadFixture(t, "isigmet.json"))
	if err != nil {
		t.Fatalf("parseISigmet: %v", err)
	}

	for index, observation := range observations {
		if observation.LayerID != "sigmet.intl" {
			t.Fatalf("observation %d LayerID = %q", index, observation.LayerID)
		}
		if observation.Category != situation.CategoryHazard {
			t.Fatalf("observation %d Category = %q", index, observation.Category)
		}
		if observation.Provenance.Provider != "aviationweather.gov" {
			t.Fatalf("observation %d provider = %q", index, observation.Provenance.Provider)
		}
		if observation.Provenance.Product != "isigmet" {
			t.Fatalf("observation %d product = %q", index, observation.Provenance.Product)
		}
		if observation.Headline == "" {
			t.Fatalf("observation %d has an empty Headline", index)
		}
	}
}

func TestParseISigmetDerivesBBoxFromGeometry(t *testing.T) {
	observations, err := parseISigmet(loadFixture(t, "isigmet.json"))
	if err != nil {
		t.Fatalf("parseISigmet: %v", err)
	}

	// The store answers viewport queries from these four columns rather than
	// PostGIS, so a missing or wrong box makes the layer invisible when panned
	// to, while the row sits in the table looking healthy.
	for index, observation := range observations {
		want, ok := situation.BBoxOf(observation.Geometry)
		if !ok {
			t.Fatalf("observation %d has geometry with no derivable box", index)
		}
		if observation.BBox != want {
			t.Fatalf("observation %d box = %+v, want %+v", index, observation.BBox, want)
		}
	}
}
