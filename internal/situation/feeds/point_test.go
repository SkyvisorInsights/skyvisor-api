package feeds

import (
	"strings"
	"testing"
	"time"
)

func TestParseOpenMeteoReadsNaiveTimeAsUTC(t *testing.T) {
	// Open-Meteo sends "2026-08-28T11:30" with no zone suffix, alongside
	// utc_offset_seconds 0. Go's RFC3339 parser rejects it outright, and a
	// layout without a zone yields a time in the local zone — which is UTC on a
	// server and something else on a laptop, so it passes in CI and lies in
	// development.
	sample := loadFixture(t, "openmeteo_forecast.json")

	reading, err := parseOpenMeteoCurrent(sample)
	if err != nil {
		t.Fatalf("parseOpenMeteoCurrent: %v", err)
	}
	if reading.ObservedAt.IsZero() {
		t.Fatal("ObservedAt is zero")
	}
	if reading.ObservedAt.Location() != time.UTC {
		t.Errorf("location = %s, want UTC", reading.ObservedAt.Location())
	}
	if got := reading.Values["temperature_2m"]; got == 0 {
		t.Error("temperature_2m is missing")
	}
	// Units travel with the numbers: 3.3 means nothing without knowing it is
	// knots rather than metres per second.
	if reading.Units["wind_speed_10m"] == "" {
		t.Error("wind_speed_10m has no unit")
	}
}

func TestParseOpenMeteoHandlesMarineAndAirQuality(t *testing.T) {
	marine, err := parseOpenMeteoCurrent(loadFixture(t, "openmeteo_marine.json"))
	if err != nil {
		t.Fatalf("marine: %v", err)
	}
	if _, ok := marine.Values["wave_height"]; !ok {
		t.Error("wave_height is missing")
	}

	air, err := parseOpenMeteoCurrent(loadFixture(t, "openmeteo_air.json"))
	if err != nil {
		t.Fatalf("air: %v", err)
	}
	// One parser for three endpoints: they differ only in which keys the
	// current block carries, so reading it generically avoids three structs
	// that drift apart.
	if _, ok := air.Values["pm10"]; !ok {
		t.Error("pm10 is missing")
	}
}

func TestParseOpenMeteoRejectsAnErrorBody(t *testing.T) {
	// Open-Meteo answers a bad request with {"error":true,"reason":"..."}.
	body := []byte(`{"error":true,"reason":"Latitude must be in range of -90 to 90"}`)

	_, err := parseOpenMeteoCurrent(body)
	if err == nil {
		t.Fatal("an error body was accepted")
	}
	if got := err.Error(); !strings.Contains(got, "Latitude") {
		t.Errorf("err = %q, want it to carry the provider's reason", got)
	}
}

func TestParseMETARToleratesAVariableWindDirection(t *testing.T) {
	// wdir is a number most of the time and the string "VRB" when the wind is
	// variable. A plain int field fails the whole record rather than one field,
	// so a gusty afternoon at a busy airport would blank the entire block.
	sample := loadFixture(t, "metar.json")

	report, err := parseMETAR(sample)
	if err != nil {
		t.Fatalf("parseMETAR: %v", err)
	}
	if report.ICAO != "LPPT" {
		t.Errorf("ICAO = %q", report.ICAO)
	}
	if report.Raw == "" {
		t.Error("the raw observation is missing")
	}
	if report.ObservedAt.IsZero() {
		t.Error("ObservedAt is zero")
	}
	// The station's own position, which saves a lookup to place the report.
	if report.Latitude == 0 && report.Longitude == 0 {
		t.Error("no station position")
	}
}

func TestParseMETARKeepsVariableWindAsAnAttribute(t *testing.T) {
	body := []byte(`[{"icaoId":"LPPT","reportTime":"2026-08-28T11:00:00.000Z","obsTime":1787914800,
        "lat":38.77,"lon":-9.13,"temp":23,"wdir":"VRB","wspd":7,"visib":"6+","altim":1022,
        "rawOb":"METAR LPPT 281100Z VRB07G19KT 9999 SCT028 23/15 Q1022 NOSIG"}]`)

	report, err := parseMETAR(body)
	if err != nil {
		t.Fatalf("parseMETAR: %v", err)
	}
	// A variable wind is real information, not missing data: it says the
	// direction is unsteady, which matters for a runway choice.
	if report.Attributes["wind_direction"] != "VRB" {
		t.Errorf("wind_direction = %q, want VRB", report.Attributes["wind_direction"])
	}
	if _, ok := report.Values["wind_direction_deg"]; ok {
		t.Error("a variable wind was recorded as a numeric bearing")
	}
	if got := report.Values["wind_speed_kt"]; got != 7 {
		t.Errorf("wind_speed_kt = %v, want 7", got)
	}
}

func TestParseMETARReadsANumericWindDirection(t *testing.T) {
	body := []byte(`[{"icaoId":"EGLL","reportTime":"2026-08-28T11:00:00.000Z","obsTime":1787914800,
        "lat":51.5,"lon":-0.45,"wdir":240,"wspd":12,"visib":"10+","rawOb":"METAR EGLL ..."}]`)

	report, err := parseMETAR(body)
	if err != nil {
		t.Fatalf("parseMETAR: %v", err)
	}
	if got := report.Values["wind_direction_deg"]; got != 240 {
		t.Errorf("wind_direction_deg = %v, want 240", got)
	}
	if report.Attributes["wind_direction"] != "240" {
		t.Errorf("wind_direction = %q", report.Attributes["wind_direction"])
	}
}

func TestParseMETARToleratesAQualifiedVisibility(t *testing.T) {
	// visib is "6+" or "10+" when the ceiling is unlimited, and a bare number
	// otherwise. Same polymorphism as wdir, same consequence.
	body := []byte(`[{"icaoId":"LPPT","reportTime":"2026-08-28T11:00:00.000Z","obsTime":1787914800,
        "lat":1,"lon":2,"visib":"6+","rawOb":"x"}]`)

	report, err := parseMETAR(body)
	if err != nil {
		t.Fatalf("parseMETAR: %v", err)
	}
	if report.Attributes["visibility"] != "6+" {
		t.Errorf("visibility = %q", report.Attributes["visibility"])
	}
}

func TestParseMETARRejectsAnEmptyResult(t *testing.T) {
	// An unknown ICAO returns [], which is not an error but is not a report
	// either. Returning a zero-valued block would show a station that reads
	// 0 degrees and calm.
	if _, err := parseMETAR([]byte(`[]`)); err == nil {
		t.Fatal("an empty result was accepted as a report")
	}
}

func TestParseTAFReadsTheValidityWindow(t *testing.T) {
	report, err := parseTAF(loadFixture(t, "taf.json"))
	if err != nil {
		t.Fatalf("parseTAF: %v", err)
	}
	if report.ICAO != "LPPT" {
		t.Errorf("ICAO = %q", report.ICAO)
	}
	if report.Raw == "" {
		t.Error("the raw forecast is missing")
	}
	// A forecast without its window is unreadable: the whole point is what it
	// says about the next several hours.
	if report.ValidFrom.IsZero() || report.ValidTo.IsZero() {
		t.Errorf("validity = %s..%s", report.ValidFrom, report.ValidTo)
	}
	if !report.ValidTo.After(report.ValidFrom) {
		t.Error("the validity window runs backwards")
	}
	if report.ValidFrom.Location() != time.UTC {
		t.Error("not UTC")
	}
}
