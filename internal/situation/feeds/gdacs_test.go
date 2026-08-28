package feeds

import (
	"strings"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

func TestParseGDACSResolvesNamespacedFields(t *testing.T) {
	observations, err := parseGDACS(loadFixture(t, "gdacs.xml"))
	if err != nil {
		t.Fatalf("parseGDACS: %v", err)
	}
	if len(observations) == 0 {
		t.Fatal("no observations")
	}

	// encoding/xml matches on namespace URI, not prefix. Getting the tag wrong
	// yields a struct field that is silently empty rather than an error, so
	// every namespaced field is asserted rather than assumed.
	for index, observation := range observations {
		if observation.SourceID == "" {
			t.Fatalf("observation %d has no guid-derived SourceID", index)
		}
		if observation.Headline == "" {
			t.Fatalf("observation %d has no title", index)
		}
		if observation.Link == "" {
			t.Fatalf("observation %d has no link", index)
		}
		if observation.Attributes["event_type"] == "" {
			t.Fatalf("observation %d has no gdacs:eventtype", index)
		}
		if observation.Attributes["alert_level"] == "" {
			t.Fatalf("observation %d has no gdacs:alertlevel", index)
		}
		if len(observation.Geometry) == 0 {
			t.Fatalf("observation %d has no geo:Point geometry", index)
		}
		if observation.ObservedAt.IsZero() {
			t.Fatalf("observation %d has no gdacs:fromdate", index)
		}
	}
}

func TestParseGDACSReadsRFC1123Dates(t *testing.T) {
	observations, err := parseGDACS(loadFixture(t, "gdacs.xml"))
	if err != nil {
		t.Fatalf("parseGDACS: %v", err)
	}

	// A fourth date format across four feeds: RFC1123 here, RFC3339 from EONET,
	// epoch seconds from NOAA, epoch milliseconds from USGS.
	for index, observation := range observations {
		if observation.ObservedAt.Location() != time.UTC {
			t.Fatalf("observation %d is not UTC: %s", index, observation.ObservedAt.Location())
		}
		if observation.ObservedAt.Year() < 2000 || observation.ObservedAt.Year() > 2100 {
			t.Fatalf("observation %d ObservedAt = %s", index, observation.ObservedAt)
		}
	}
}

func TestParseGDACSTransposesTheBoundingBox(t *testing.T) {
	// GDACS orders its bbox lonmin lonmax latmin latmax. Every other bbox in
	// this codebase is minLon minLat maxLon maxLat. Reading it positionally
	// puts a Chinese earthquake's box across the equator into the Indian Ocean,
	// and viewport queries then silently miss it.
	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:geo="http://www.w3.org/2003/01/geo/wgs84_pos#" xmlns:gdacs="http://www.gdacs.org">
<channel><item>
  <title>Orange earthquake in China</title>
  <link>https://example.test/eq</link>
  <guid isPermaLink="false">EQ1</guid>
  <geo:Point><geo:lat>29.2752</geo:lat><geo:long>105.229</geo:long></geo:Point>
  <gdacs:bbox>101.229 109.229 25.2752 33.2752</gdacs:bbox>
  <gdacs:eventtype>EQ</gdacs:eventtype>
  <gdacs:alertlevel>Orange</gdacs:alertlevel>
  <gdacs:iscurrent>true</gdacs:iscurrent>
  <gdacs:fromdate>Fri, 28 Aug 2026 05:13:35 GMT</gdacs:fromdate>
</item></channel></rss>`)

	observations, err := parseGDACS(body)
	if err != nil {
		t.Fatalf("parseGDACS: %v", err)
	}
	if len(observations) != 1 {
		t.Fatalf("got %d observations, want 1", len(observations))
	}

	box := observations[0].BBox
	if box.MinLon != 101.229 || box.MaxLon != 109.229 {
		t.Errorf("longitude = [%v %v], want [101.229 109.229]", box.MinLon, box.MaxLon)
	}
	if box.MinLat != 25.2752 || box.MaxLat != 33.2752 {
		t.Errorf("latitude = [%v %v], want [25.2752 33.2752]", box.MinLat, box.MaxLat)
	}
}

func TestParseGDACSGradesByAlertLevel(t *testing.T) {
	observations, err := parseGDACS(loadFixture(t, "gdacs.xml"))
	if err != nil {
		t.Fatalf("parseGDACS: %v", err)
	}

	byLevel := map[string]situation.Observation{}
	for _, observation := range observations {
		byLevel[observation.Attributes["alert_level"]] = observation
	}

	// Alert level is GDACS's own assessment of humanitarian impact and is the
	// only ranking signal comparable across floods, fires and earthquakes.
	orange, hasOrange := byLevel["Orange"]
	green, hasGreen := byLevel["Green"]
	if !hasOrange || !hasGreen {
		t.Skipf("fixture lacks both levels: %v", byLevel)
	}
	if orange.SeverityScore <= green.SeverityScore {
		t.Errorf("Orange scored %d, Green %d", orange.SeverityScore, green.SeverityScore)
	}
}

func TestParseGDACSMapsEventTypesToCategories(t *testing.T) {
	observations, err := parseGDACS(loadFixture(t, "gdacs.xml"))
	if err != nil {
		t.Fatalf("parseGDACS: %v", err)
	}

	seen := map[situation.Category]int{}
	for _, observation := range observations {
		seen[observation.Category]++
	}
	// The fixture carries wildfires, earthquakes, cyclones, floods and drought.
	// A wildfire is not a generic hazard and an earthquake is not a fire.
	if seen[situation.CategoryFire] == 0 {
		t.Errorf("no fire observations: %v", seen)
	}
	if seen[situation.CategorySeismic] == 0 {
		t.Errorf("no seismic observations: %v", seen)
	}
}

func TestParseGDACSKeepsOnlyCurrentEvents(t *testing.T) {
	// GDACS keeps recently-ended events in the feed with iscurrent false. This
	// layer replaces its rows, so including them would put finished disasters
	// back on the map every cycle.
	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:geo="http://www.w3.org/2003/01/geo/wgs84_pos#" xmlns:gdacs="http://www.gdacs.org">
<channel>
<item>
  <title>Live flood</title><link>https://example.test/1</link><guid>FL1</guid>
  <geo:Point><geo:lat>1</geo:lat><geo:long>2</geo:long></geo:Point>
  <gdacs:eventtype>FL</gdacs:eventtype><gdacs:alertlevel>Green</gdacs:alertlevel>
  <gdacs:iscurrent>true</gdacs:iscurrent>
  <gdacs:fromdate>Fri, 28 Aug 2026 05:13:35 GMT</gdacs:fromdate>
</item>
<item>
  <title>Finished flood</title><link>https://example.test/2</link><guid>FL2</guid>
  <geo:Point><geo:lat>3</geo:lat><geo:long>4</geo:long></geo:Point>
  <gdacs:eventtype>FL</gdacs:eventtype><gdacs:alertlevel>Green</gdacs:alertlevel>
  <gdacs:iscurrent>false</gdacs:iscurrent>
  <gdacs:fromdate>Fri, 21 Aug 2026 05:13:35 GMT</gdacs:fromdate>
</item>
</channel></rss>`)

	observations, err := parseGDACS(body)
	if err != nil {
		t.Fatalf("parseGDACS: %v", err)
	}
	if len(observations) != 1 {
		t.Fatalf("got %d observations, want 1", len(observations))
	}
	if observations[0].Headline != "Live flood" {
		t.Errorf("kept %q", observations[0].Headline)
	}
}

func TestParseGDACSSkipsAMalformedItemWithoutLosingTheBatch(t *testing.T) {
	// GDACS changes its feed shape without notice and there is no fallback
	// source for this layer. One bad item must cost one item, not the batch.
	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:geo="http://www.w3.org/2003/01/geo/wgs84_pos#" xmlns:gdacs="http://www.gdacs.org">
<channel>
<item>
  <title>No coordinates</title><link>https://example.test/1</link><guid>X1</guid>
  <gdacs:eventtype>FL</gdacs:eventtype><gdacs:alertlevel>Green</gdacs:alertlevel>
  <gdacs:iscurrent>true</gdacs:iscurrent>
  <gdacs:fromdate>Fri, 28 Aug 2026 05:13:35 GMT</gdacs:fromdate>
</item>
<item>
  <title>Unreadable date</title><link>https://example.test/2</link><guid>X2</guid>
  <geo:Point><geo:lat>1</geo:lat><geo:long>2</geo:long></geo:Point>
  <gdacs:eventtype>FL</gdacs:eventtype><gdacs:alertlevel>Green</gdacs:alertlevel>
  <gdacs:iscurrent>true</gdacs:iscurrent>
  <gdacs:fromdate>whenever</gdacs:fromdate>
</item>
<item>
  <title>Good one</title><link>https://example.test/3</link><guid>X3</guid>
  <geo:Point><geo:lat>5</geo:lat><geo:long>6</geo:long></geo:Point>
  <gdacs:eventtype>FL</gdacs:eventtype><gdacs:alertlevel>Green</gdacs:alertlevel>
  <gdacs:iscurrent>true</gdacs:iscurrent>
  <gdacs:fromdate>Fri, 28 Aug 2026 05:13:35 GMT</gdacs:fromdate>
</item>
</channel></rss>`)

	observations, err := parseGDACS(body)
	if err != nil {
		t.Fatalf("parseGDACS: %v", err)
	}
	if len(observations) != 1 {
		t.Fatalf("got %d observations, want 1", len(observations))
	}
	if observations[0].Headline != "Good one" {
		t.Errorf("kept %q", observations[0].Headline)
	}
}

func TestParseGDACSRejectsSomethingThatIsNotTheFeed(t *testing.T) {
	// An HTML error page is what a proxy or an outage actually returns.
	// Accepting it as an empty feed would clear every disaster from the map.
	if _, err := parseGDACS([]byte("<html><body>502 Bad Gateway</body></html>")); err == nil {
		t.Fatal("an HTML error page was accepted as the feed")
	}
}

func TestParseGDACSIdentitiesAreStableAndUnique(t *testing.T) {
	body := loadFixture(t, "gdacs.xml")
	first, err := parseGDACS(body)
	if err != nil {
		t.Fatalf("parseGDACS: %v", err)
	}
	second, err := parseGDACS(body)
	if err != nil {
		t.Fatalf("parseGDACS: %v", err)
	}

	seen := make(map[string]struct{}, len(first))
	for index, observation := range first {
		if _, clash := seen[observation.SourceID]; clash {
			t.Fatalf("duplicate SourceID %q", observation.SourceID)
		}
		seen[observation.SourceID] = struct{}{}
		if observation.Fingerprint != second[index].Fingerprint {
			t.Fatalf("observation %d fingerprint changed between identical parses", index)
		}
	}
}

func TestParseGDACSCarriesSeverityAndPopulationMetrics(t *testing.T) {
	observations, err := parseGDACS(loadFixture(t, "gdacs.xml"))
	if err != nil {
		t.Fatalf("parseGDACS: %v", err)
	}

	var withSeverity, withCountry int
	for _, observation := range observations {
		if _, ok := observation.Metrics["severity"]; ok {
			withSeverity++
		}
		if observation.Attributes["country"] != "" {
			withCountry++
		}
	}
	// These are the numbers that let a reader tell a magnitude 5 from a
	// magnitude 7 without opening the report.
	if withSeverity == 0 {
		t.Error("no observation carries a severity metric")
	}
	if withCountry == 0 {
		t.Error("no observation carries a country")
	}
}

func TestGDACSDescriptorDeclaresItsTerms(t *testing.T) {
	descriptor := NewGDACS("", "skyvisor-test/1.0").Descriptor()

	if descriptor.LayerID != "gdacs" {
		t.Errorf("LayerID = %q", descriptor.LayerID)
	}
	if !strings.Contains(descriptor.Attribution, "GDACS") {
		t.Errorf("Attribution = %q", descriptor.Attribution)
	}
	if descriptor.Licence == "" {
		t.Error("Licence is empty")
	}
	// The feed is the current set of active disasters, so an event that leaves
	// it has ended and should leave the map.
	if !descriptor.Replace {
		t.Error("Replace = false")
	}
}
