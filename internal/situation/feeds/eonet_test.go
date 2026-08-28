package feeds

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

func TestParseEONETEmitsOneObservationPerEvent(t *testing.T) {
	observations, err := parseEONET(loadFixture(t, "eonet.json"))
	if err != nil {
		t.Fatalf("parseEONET: %v", err)
	}
	if len(observations) != 60 {
		t.Fatalf("got %d observations, want 60", len(observations))
	}

	// An event carries a track, not a single position: one storm in the fixture
	// has 62 geometry entries. Emitting one observation per point would put a
	// single storm on the map sixty-two times.
	seen := make(map[string]struct{}, len(observations))
	for index, observation := range observations {
		if _, clash := seen[observation.SourceID]; clash {
			t.Fatalf("observation %d duplicates SourceID %q", index, observation.SourceID)
		}
		seen[observation.SourceID] = struct{}{}
	}
}

func TestParseEONETUsesTheMostRecentPositionInATrack(t *testing.T) {
	// A storm's current position is the last point in its track. Taking the
	// first would draw every hurricane where it was days ago.
	body := []byte(`{"events":[{
        "id":"EONET_track","title":"Tropical Storm Test","link":"https://example.test/t",
        "categories":[{"id":"severeStorms","title":"Severe Storms"}],
        "geometry":[
          {"type":"Point","coordinates":[-40.0,15.0],"date":"2026-08-25T00:00:00Z"},
          {"type":"Point","coordinates":[-50.0,20.0],"date":"2026-08-27T00:00:00Z"},
          {"type":"Point","coordinates":[-45.0,18.0],"date":"2026-08-26T00:00:00Z"}
        ]}]}`)

	observations, err := parseEONET(body)
	if err != nil {
		t.Fatalf("parseEONET: %v", err)
	}
	if len(observations) != 1 {
		t.Fatalf("got %d observations, want 1", len(observations))
	}

	var geometry struct {
		Coordinates []float64 `json:"coordinates"`
	}
	if err := json.Unmarshal(observations[0].Geometry, &geometry); err != nil {
		t.Fatalf("unmarshal geometry: %v", err)
	}
	// The 27th is the latest date, even though it is not last in the array.
	if geometry.Coordinates[0] != -50.0 || geometry.Coordinates[1] != 20.0 {
		t.Errorf("coordinates = %v, want the 27 August position", geometry.Coordinates)
	}
	if want := time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC); !observations[0].ObservedAt.Equal(want) {
		t.Errorf("ObservedAt = %s, want %s", observations[0].ObservedAt, want)
	}
	if got := observations[0].Metrics["track_points"]; got != 3 {
		t.Errorf("track_points = %v, want 3", got)
	}
}

func TestParseEONETNormalisesDatesToUTC(t *testing.T) {
	// EONET sends RFC3339, sometimes with a non-zero offset, where USGS sends
	// epoch milliseconds and aviationweather sends epoch seconds. Three feeds,
	// three encodings, one instant.
	body := []byte(`{"events":[{
        "id":"EONET_offset","title":"Offset Test","link":"https://example.test/o",
        "categories":[{"id":"wildfires","title":"Wildfires"}],
        "geometry":[{"type":"Point","coordinates":[1.0,2.0],"date":"2026-08-27T14:30:00+02:00"}]}]}`)

	observations, err := parseEONET(body)
	if err != nil {
		t.Fatalf("parseEONET: %v", err)
	}
	want := time.Date(2026, 8, 27, 12, 30, 0, 0, time.UTC)
	if !observations[0].ObservedAt.Equal(want) {
		t.Errorf("ObservedAt = %s, want %s", observations[0].ObservedAt, want)
	}
	if observations[0].ObservedAt.Location() != time.UTC {
		t.Errorf("location = %s, want UTC", observations[0].ObservedAt.Location())
	}
}

func TestParseEONETMapsCategoriesToSituationCategories(t *testing.T) {
	observations, err := parseEONET(loadFixture(t, "eonet.json"))
	if err != nil {
		t.Fatalf("parseEONET: %v", err)
	}

	byCategory := map[situation.Category]int{}
	for _, observation := range observations {
		byCategory[observation.Category]++
	}
	// The fixture holds wildfires and severe storms. A wildfire is not a
	// generic hazard: the rail groups by category, and collapsing them would
	// make the grouping meaningless.
	if byCategory[situation.CategoryFire] == 0 {
		t.Errorf("no fire observations, got %v", byCategory)
	}
	if byCategory[situation.CategoryHazard] == 0 {
		t.Errorf("no hazard observations, got %v", byCategory)
	}
}

func TestParseEONETPassesPolygonGeometryThrough(t *testing.T) {
	// No live event carried a polygon when this was written, but EONET
	// documents them, and the mapper must not assume points. Rebuilding
	// geometry by hand is what would break here.
	body := []byte(`{"events":[{
        "id":"EONET_poly","title":"Ice Shelf","link":"https://example.test/p",
        "categories":[{"id":"seaLakeIce","title":"Sea and Lake Ice"}],
        "geometry":[{"type":"Polygon","coordinates":[[[0.0,0.0],[1.0,0.0],[1.0,1.0],[0.0,0.0]]],"date":"2026-08-27T00:00:00Z"}]}]}`)

	observations, err := parseEONET(body)
	if err != nil {
		t.Fatalf("parseEONET: %v", err)
	}
	if len(observations) != 1 {
		t.Fatalf("got %d observations, want 1", len(observations))
	}

	var geometry struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(observations[0].Geometry, &geometry); err != nil {
		t.Fatalf("unmarshal geometry: %v", err)
	}
	if geometry.Type != "Polygon" {
		t.Errorf("geometry type = %q, want Polygon", geometry.Type)
	}
	// The bbox must be derived from the ring, not from a point it is not.
	box := observations[0].BBox
	if box.MaxLon != 1 || box.MaxLat != 1 {
		t.Errorf("bbox = %+v, want it to span the ring", box)
	}
}

func TestParseEONETSkipsClosedEvents(t *testing.T) {
	// A closed event is over. Leaving it on the map is how a wildfire that
	// finished last month keeps drawing attention away from one burning now.
	body := []byte(`{"events":[
        {"id":"EONET_open","title":"Open","link":"https://example.test/o","closed":null,
         "categories":[{"id":"wildfires","title":"Wildfires"}],
         "geometry":[{"type":"Point","coordinates":[1.0,2.0],"date":"2026-08-27T00:00:00Z"}]},
        {"id":"EONET_closed","title":"Closed","link":"https://example.test/c","closed":"2026-08-20T00:00:00Z",
         "categories":[{"id":"wildfires","title":"Wildfires"}],
         "geometry":[{"type":"Point","coordinates":[3.0,4.0],"date":"2026-08-19T00:00:00Z"}]}
    ]}`)

	observations, err := parseEONET(body)
	if err != nil {
		t.Fatalf("parseEONET: %v", err)
	}
	if len(observations) != 1 {
		t.Fatalf("got %d observations, want 1", len(observations))
	}
	if observations[0].SourceID != "EONET_open" {
		t.Errorf("kept %q, want the open event", observations[0].SourceID)
	}
}

func TestParseEONETSkipsEventsWithNoGeometry(t *testing.T) {
	// An event with no position cannot be drawn. Keeping it would put a marker
	// at the origin, in the Gulf of Guinea, which looks like real data.
	body := []byte(`{"events":[{
        "id":"EONET_nogeo","title":"No geometry","link":"https://example.test/n",
        "categories":[{"id":"wildfires","title":"Wildfires"}],
        "geometry":[]}]}`)

	observations, err := parseEONET(body)
	if err != nil {
		t.Fatalf("parseEONET: %v", err)
	}
	if len(observations) != 0 {
		t.Errorf("got %d observations, want 0", len(observations))
	}
}

func TestParseEONETRefusesATruncatedFeed(t *testing.T) {
	// EONET has well over a thousand open events, and the API truncates to
	// whatever limit is asked for. This layer replaces its rows on every poll,
	// which is only sound when the feed is the complete current picture — a
	// truncated page would delete everything past the cut and re-add it on the
	// next cycle, flapping the map and churning the table.
	//
	// The query is bounded by days so the result is complete in practice; this
	// is the guard for when it stops being.
	events := make([]string, 0, eonetRequestLimit)
	for index := range eonetRequestLimit {
		events = append(events, `{
            "id":"EONET_`+strconv.Itoa(index)+`","title":"Event","link":"https://example.test/e",
            "categories":[{"id":"wildfires","title":"Wildfires"}],
            "geometry":[{"type":"Point","coordinates":[1.0,2.0],"date":"2026-08-27T00:00:00Z"}]}`)
	}
	body := []byte(`{"events":[` + strings.Join(events, ",") + `]}`)

	if _, err := parseEONET(body); err == nil {
		t.Fatal("a feed filling the request limit was accepted as complete")
	}
}
