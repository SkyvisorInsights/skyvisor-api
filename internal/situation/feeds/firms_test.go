package feeds

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

// The FIRMS CSV shape could not be verified against the live service: it needs
// a free MAP_KEY nobody has registered for this deployment, and the API docs
// render their column list client-side. The parser is therefore driven by the
// header row rather than by column position, so a different column order, an
// extra column, or a renamed instrument field costs nothing. These fixtures
// exercise that tolerance rather than asserting one true layout.
const firmsVIIRS = `country_id,latitude,longitude,bright_ti4,scan,track,acq_date,acq_time,satellite,instrument,confidence,version,bright_ti5,frp,daynight
PRT,39.7436,-8.8071,330.5,0.42,0.38,2026-08-28,0412,N,VIIRS,n,2.0NRT,289.1,4.8,N
ESP,40.1234,-3.5678,367.2,0.51,0.47,2026-08-28,1330,N,VIIRS,h,2.0NRT,301.4,52.6,D`

func TestParseFIRMSReadsColumnsByName(t *testing.T) {
	observations, err := parseFIRMS([]byte(firmsVIIRS))
	if err != nil {
		t.Fatalf("parseFIRMS: %v", err)
	}
	if len(observations) != 2 {
		t.Fatalf("got %d observations, want 2", len(observations))
	}

	first := observations[0]
	if first.LayerID != "fire.firms" {
		t.Errorf("LayerID = %q", first.LayerID)
	}
	if first.Category != situation.CategoryFire {
		t.Errorf("Category = %q", first.Category)
	}
	if got := first.Metrics["frp_mw"]; got != 4.8 {
		t.Errorf("frp_mw = %v, want 4.8", got)
	}
	if first.Attributes["country"] != "PRT" {
		t.Errorf("country = %q", first.Attributes["country"])
	}
}

func TestParseFIRMSToleratesReorderedColumns(t *testing.T) {
	// Reading by position is the obvious way to parse a CSV and the wrong one
	// here: the layout is unverified, and a positional parser that is wrong
	// puts fires in the sea rather than failing.
	reordered := `frp,latitude,acq_date,longitude,acq_time,confidence,daynight
7.5,-33.9,2026-08-28,18.4,0930,n,D`

	observations, err := parseFIRMS([]byte(reordered))
	if err != nil {
		t.Fatalf("parseFIRMS: %v", err)
	}
	if len(observations) != 1 {
		t.Fatalf("got %d observations, want 1", len(observations))
	}
	if got := observations[0].Metrics["frp_mw"]; got != 7.5 {
		t.Errorf("frp_mw = %v, want 7.5", got)
	}

	box := observations[0].BBox
	if box.MinLon != 18.4 || box.MinLat != -33.9 {
		t.Errorf("position = %v,%v, want 18.4,-33.9", box.MinLon, box.MinLat)
	}
}

func TestParseFIRMSCombinesDateAndTimeToUTC(t *testing.T) {
	// acq_time is HHMM with the leading zero often dropped, in a separate
	// column from the date. A fifth date encoding across five feeds.
	observations, err := parseFIRMS([]byte(firmsVIIRS))
	if err != nil {
		t.Fatalf("parseFIRMS: %v", err)
	}

	want := time.Date(2026, 8, 28, 4, 12, 0, 0, time.UTC)
	if !observations[0].ObservedAt.Equal(want) {
		t.Errorf("ObservedAt = %s, want %s", observations[0].ObservedAt, want)
	}
	if observations[0].ObservedAt.Location() != time.UTC {
		t.Error("not UTC")
	}
}

func TestParseFIRMSHandlesAShortAcquisitionTime(t *testing.T) {
	// "412" rather than "0412" is what the feed sends before 10:00 UTC.
	// Parsing it as 41:20 or failing outright both lose a detection.
	short := `latitude,longitude,acq_date,acq_time,frp,confidence
1.0,2.0,2026-08-28,412,3.3,n`

	observations, err := parseFIRMS([]byte(short))
	if err != nil {
		t.Fatalf("parseFIRMS: %v", err)
	}
	want := time.Date(2026, 8, 28, 4, 12, 0, 0, time.UTC)
	if !observations[0].ObservedAt.Equal(want) {
		t.Errorf("ObservedAt = %s, want %s", observations[0].ObservedAt, want)
	}
}

func TestParseFIRMSGradesByFireRadiativePower(t *testing.T) {
	observations, err := parseFIRMS([]byte(firmsVIIRS))
	if err != nil {
		t.Fatalf("parseFIRMS: %v", err)
	}

	// A 52 MW detection and a 4.8 MW one are not the same event. Fire
	// radiative power is the only intensity signal the feed carries.
	weak, strong := observations[0], observations[1]
	if strong.SeverityScore <= weak.SeverityScore {
		t.Errorf("52 MW scored %d, 4.8 MW scored %d", strong.SeverityScore, weak.SeverityScore)
	}
}

func TestParseFIRMSSkipsUnusableRows(t *testing.T) {
	body := `latitude,longitude,acq_date,acq_time,frp
notanumber,2.0,2026-08-28,0412,1.0
1.0,,2026-08-28,0412,1.0
1.0,2.0,notadate,0412,1.0
3.0,4.0,2026-08-28,0412,1.0`

	observations, err := parseFIRMS([]byte(body))
	if err != nil {
		t.Fatalf("parseFIRMS: %v", err)
	}
	// One bad row costs one detection, not the pass. A satellite feed with a
	// truncated final line is normal.
	if len(observations) != 1 {
		t.Fatalf("got %d observations, want 1", len(observations))
	}
}

func TestParseFIRMSRejectsAMissingHeader(t *testing.T) {
	// Without latitude and longitude columns there is nothing to place, and
	// guessing at positions is how fires end up in the Gulf of Guinea.
	if _, err := parseFIRMS([]byte("a,b,c\n1,2,3")); err == nil {
		t.Fatal("a CSV with no position columns was accepted")
	}
}

func TestParseFIRMSRejectsAnErrorBody(t *testing.T) {
	// The service answers a bad key with "Invalid MAP_KEY." and HTTP 200,
	// exactly as GDELT answers a bad query with prose.
	if _, err := parseFIRMS([]byte("Invalid MAP_KEY.")); err == nil {
		t.Fatal("an error body was accepted as a CSV")
	}
}

func TestParseFIRMSIdentitiesAreStableAndUnique(t *testing.T) {
	first, err := parseFIRMS([]byte(firmsVIIRS))
	if err != nil {
		t.Fatalf("parseFIRMS: %v", err)
	}
	second, err := parseFIRMS([]byte(firmsVIIRS))
	if err != nil {
		t.Fatalf("parseFIRMS: %v", err)
	}

	// The feed carries no identifier of its own, so identity is derived from
	// position plus acquisition time. Two satellites detecting the same fire in
	// the same minute is one row for us, which is the right answer.
	seen := map[string]struct{}{}
	for index, observation := range first {
		if observation.SourceID == "" {
			t.Fatalf("observation %d has an empty SourceID", index)
		}
		if _, clash := seen[observation.SourceID]; clash {
			t.Fatalf("duplicate SourceID %q", observation.SourceID)
		}
		seen[observation.SourceID] = struct{}{}
		if observation.Fingerprint != second[index].Fingerprint {
			t.Fatalf("observation %d fingerprint is unstable", index)
		}
	}
}

func TestFIRMSWithoutAKeyIsUnavailableRatherThanBroken(t *testing.T) {
	collector := NewFIRMS("", "", "skyvisor-test/1.0")

	// A missing credential is a deployment choice, not an outage. The catalogue
	// says "not configured" and the scheduler leaves it alone rather than
	// retrying and backing off forever.
	descriptor := collector.Descriptor()
	if descriptor.Available {
		t.Error("Available = true with no MAP_KEY")
	}
	if _, err := collector.Collect(context.Background(), situation.State{}); !errors.Is(err, situation.ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

func TestFIRMSWithAKeyIsAvailableAndPaid(t *testing.T) {
	descriptor := NewFIRMS("", "a-map-key", "skyvisor-test/1.0").Descriptor()

	if !descriptor.Available {
		t.Error("Available = false with a MAP_KEY configured")
	}
	if descriptor.MinPlan != domain.PlanPro {
		t.Errorf("MinPlan = %q, want pro", descriptor.MinPlan)
	}
	// NASA asks for acknowledgement and restricts archive redistribution.
	if descriptor.Attribution == "" || descriptor.Licence == "" {
		t.Error("terms are missing")
	}
	// A rolling window of detections, not the current state of the world: a
	// detection leaving the window has aged out, not been retracted.
	if descriptor.Replace {
		t.Error("Replace = true")
	}
}
