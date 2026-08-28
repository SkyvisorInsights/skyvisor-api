package feeds

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/fetch"
)

// PointReading is one upstream's answer about one place.
//
// Values and Units are parallel maps rather than a struct per endpoint: the
// three Open-Meteo services differ only in which keys their current block
// carries, and three structs would drift apart for no benefit.
type PointReading struct {
	Values     map[string]float64
	Units      map[string]string
	ObservedAt time.Time
}

// openMeteoNaiveTime is the layout Open-Meteo actually sends.
//
// "2026-08-28T11:30" has no zone suffix, so RFC3339 rejects it outright, and
// parsing without a location yields the local zone — UTC on a server and
// something else on a laptop, which passes in CI and lies in development.
// time.ParseInLocation with UTC is what makes it mean what the payload says
// alongside utc_offset_seconds 0.
const openMeteoNaiveTime = "2006-01-02T15:04"

func parseOpenMeteoCurrent(body []byte) (PointReading, error) {
	var payload struct {
		Error        bool              `json:"error"`
		Reason       string            `json:"reason"`
		Current      map[string]any    `json:"current"`
		CurrentUnits map[string]string `json:"current_units"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return PointReading{}, fmt.Errorf("decode open-meteo: %w", err)
	}
	if payload.Error {
		return PointReading{}, fmt.Errorf("open-meteo refused the request: %s", payload.Reason)
	}
	if len(payload.Current) == 0 {
		return PointReading{}, fmt.Errorf("open-meteo returned no current block")
	}

	reading := PointReading{
		Values: make(map[string]float64, len(payload.Current)),
		Units:  payload.CurrentUnits,
	}
	if reading.Units == nil {
		reading.Units = map[string]string{}
	}

	for key, raw := range payload.Current {
		switch key {
		case "time":
			text, ok := raw.(string)
			if !ok {
				continue
			}
			at, err := time.ParseInLocation(openMeteoNaiveTime, strings.TrimSpace(text), time.UTC)
			if err != nil {
				continue
			}
			reading.ObservedAt = at.UTC()
		case "interval":
			// Sampling period, not an observation.
		default:
			if value, ok := raw.(float64); ok {
				reading.Values[key] = value
			}
		}
	}
	return reading, nil
}

// StationReport is a METAR or TAF for one aerodrome.
type StationReport struct {
	ICAO      string
	Name      string
	Latitude  float64
	Longitude float64
	Raw       string

	Values     map[string]float64
	Attributes map[string]string

	ObservedAt time.Time
	ValidFrom  time.Time
	ValidTo    time.Time
}

// looseNumber decodes a field NOAA sends as a number most of the time and as a
// string some of the time.
//
// wdir is a bearing until the wind is variable, when it becomes "VRB"; visib is
// a distance until the ceiling is unlimited, when it becomes "6+". A plain
// numeric field fails the entire record rather than the one value, so a gusty
// afternoon at a busy airport would blank the whole block.
type looseNumber struct {
	Text    string
	Value   float64
	Numeric bool
}

func (l *looseNumber) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" || trimmed == "" {
		return nil
	}

	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
		l.Text = strings.TrimSpace(text)
		// Some string values are still numbers, just quoted.
		if value, err := strconv.ParseFloat(l.Text, 64); err == nil {
			l.Value, l.Numeric = value, true
		}
		return nil
	}

	var value float64
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	l.Value, l.Numeric = value, true
	l.Text = strconv.FormatFloat(value, 'f', -1, 64)
	return nil
}

type providerMETAR struct {
	ICAOID     string      `json:"icaoId"`
	Name       string      `json:"name"`
	Lat        float64     `json:"lat"`
	Lon        float64     `json:"lon"`
	ReportTime string      `json:"reportTime"`
	ObsTime    int64       `json:"obsTime"`
	Temp       *float64    `json:"temp"`
	Dewp       *float64    `json:"dewp"`
	WindDir    looseNumber `json:"wdir"`
	WindSpeed  *float64    `json:"wspd"`
	WindGust   *float64    `json:"wgst"`
	Visibility looseNumber `json:"visib"`
	Altimeter  *float64    `json:"altim"`
	FlightCat  string      `json:"fltCat"`
	RawOb      string      `json:"rawOb"`
}

func parseMETAR(body []byte) (StationReport, error) {
	var records []providerMETAR
	if err := json.Unmarshal(body, &records); err != nil {
		return StationReport{}, fmt.Errorf("decode metar: %w", err)
	}
	// An unknown ICAO returns an empty array. Returning a zero-valued report
	// would show a station reading 0 degrees and calm.
	if len(records) == 0 {
		return StationReport{}, fmt.Errorf("no metar for that station")
	}
	record := records[0]

	report := StationReport{
		ICAO:       strings.TrimSpace(record.ICAOID),
		Name:       strings.TrimSpace(record.Name),
		Latitude:   record.Lat,
		Longitude:  record.Lon,
		Raw:        strings.TrimSpace(record.RawOb),
		Values:     map[string]float64{},
		Attributes: map[string]string{},
		ObservedAt: epochToUTC(record.ObsTime),
	}
	if report.ObservedAt.IsZero() {
		if at, err := time.Parse(time.RFC3339, strings.TrimSpace(record.ReportTime)); err == nil {
			report.ObservedAt = at.UTC()
		}
	}

	for key, value := range map[string]*float64{
		"temperature_c": record.Temp,
		"dewpoint_c":    record.Dewp,
		"wind_speed_kt": record.WindSpeed,
		"wind_gust_kt":  record.WindGust,
		"altimeter_hpa": record.Altimeter,
	} {
		if value != nil {
			report.Values[key] = *value
		}
	}

	// A variable wind is information, not missing data: it says the direction
	// is unsteady, which matters for a runway choice. Kept as text either way,
	// and as a bearing only when it is one.
	if record.WindDir.Text != "" {
		report.Attributes["wind_direction"] = record.WindDir.Text
		if record.WindDir.Numeric {
			report.Values["wind_direction_deg"] = record.WindDir.Value
		}
	}
	if record.Visibility.Text != "" {
		report.Attributes["visibility"] = record.Visibility.Text
		if record.Visibility.Numeric {
			report.Values["visibility_sm"] = record.Visibility.Value
		}
	}
	if category := strings.TrimSpace(record.FlightCat); category != "" {
		report.Attributes["flight_category"] = category
	}

	return report, nil
}

type providerTAF struct {
	ICAOID    string  `json:"icaoId"`
	Name      string  `json:"name"`
	Lat       float64 `json:"lat"`
	Lon       float64 `json:"lon"`
	IssueTime string  `json:"issueTime"`
	ValidFrom int64   `json:"validTimeFrom"`
	ValidTo   int64   `json:"validTimeTo"`
	RawTAF    string  `json:"rawTAF"`
}

func parseTAF(body []byte) (StationReport, error) {
	var records []providerTAF
	if err := json.Unmarshal(body, &records); err != nil {
		return StationReport{}, fmt.Errorf("decode taf: %w", err)
	}
	if len(records) == 0 {
		return StationReport{}, fmt.Errorf("no taf for that station")
	}
	record := records[0]

	report := StationReport{
		ICAO:       strings.TrimSpace(record.ICAOID),
		Name:       strings.TrimSpace(record.Name),
		Latitude:   record.Lat,
		Longitude:  record.Lon,
		Raw:        strings.TrimSpace(record.RawTAF),
		Values:     map[string]float64{},
		Attributes: map[string]string{},
		ValidFrom:  epochToUTC(record.ValidFrom),
		ValidTo:    epochToUTC(record.ValidTo),
	}
	if at, err := time.Parse(time.RFC3339, strings.TrimSpace(record.IssueTime)); err == nil {
		report.ObservedAt = at.UTC()
	}
	return report, nil
}

// Point fetches conditions for one place, on demand.
//
// Request-scoped rather than polled: these upstreams answer about a location,
// and there is no "everywhere" to poll. A viewer asking about Lisbon is what
// makes the request worth making.
type Point struct {
	forecastURL   string
	marineURL     string
	airQualityURL string
	stationURL    string
	client        *fetch.Client
}

// Default endpoints for the point services.
const (
	DefaultOpenMeteoForecastURL   = "https://api.open-meteo.com/v1/forecast"
	DefaultOpenMeteoMarineURL     = "https://marine-api.open-meteo.com/v1/marine"
	DefaultOpenMeteoAirQualityURL = "https://air-quality-api.open-meteo.com/v1/air-quality"
)

// PointOptions overrides the endpoints, for tests.
type PointOptions struct {
	ForecastURL   string
	MarineURL     string
	AirQualityURL string
	StationURL    string
}

const (
	pointLimit = 2 << 20

	// pointClientCeiling is a backstop against a connection that hangs
	// forever, not a latency budget. The caller's context is the budget.
	pointClientCeiling = 30 * time.Second
)

func NewPoint(options PointOptions, userAgent string) *Point {
	return &Point{
		forecastURL:   orDefault(options.ForecastURL, DefaultOpenMeteoForecastURL),
		marineURL:     orDefault(options.MarineURL, DefaultOpenMeteoMarineURL),
		airQualityURL: orDefault(options.AirQualityURL, DefaultOpenMeteoAirQualityURL),
		stationURL:    orDefault(options.StationURL, DefaultAviationWeatherBaseURL),
		// Deliberately generous, and not the real deadline. The caller bounds
		// the whole response with a context, and that budget is what should cut
		// a slow block off — two deadlines a second apart means neither is
		// clearly in charge, and the tighter one fires first for reasons nobody
		// reading the budget would expect.
		//
		// Measured on 2026-08-28: aviationweather.gov TAF answers in 0.15s
		// usually and spiked to 3.6s, so a five-second client timeout sat right
		// on the edge and dropped the block at random.
		client: fetch.New(pointClientCeiling, userAgent),
	}
}

func orDefault(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

// Weather returns current surface conditions.
func (p *Point) Weather(ctx context.Context, latitude, longitude float64) (PointReading, error) {
	return p.openMeteo(ctx, p.forecastURL, latitude, longitude,
		"temperature_2m,relative_humidity_2m,wind_speed_10m,wind_direction_10m,wind_gusts_10m,weather_code,visibility,precipitation",
		url.Values{"wind_speed_unit": {"kn"}})
}

// Marine returns sea state. Meaningless inland, where the service answers with
// nulls rather than an error, so the caller decides whether to ask.
func (p *Point) Marine(ctx context.Context, latitude, longitude float64) (PointReading, error) {
	return p.openMeteo(ctx, p.marineURL, latitude, longitude,
		"wave_height,wave_period,wave_direction,wind_wave_height,swell_wave_height", nil)
}

// AirQuality returns particulates and the two headline indices.
func (p *Point) AirQuality(ctx context.Context, latitude, longitude float64) (PointReading, error) {
	return p.openMeteo(ctx, p.airQualityURL, latitude, longitude,
		"pm10,pm2_5,carbon_monoxide,nitrogen_dioxide,ozone,european_aqi,us_aqi", nil)
}

func (p *Point) openMeteo(ctx context.Context, endpoint string, latitude, longitude float64, current string, extra url.Values) (PointReading, error) {
	values := url.Values{
		"latitude":  {strconv.FormatFloat(latitude, 'f', 4, 64)},
		"longitude": {strconv.FormatFloat(longitude, 'f', 4, 64)},
		"current":   {current},
		// Asking for UTC explicitly rather than relying on the default: the
		// timestamps come back without a zone suffix, so the only thing saying
		// what they mean is this parameter.
		"timezone": {"GMT"},
	}
	for key, list := range extra {
		values[key] = list
	}

	body, err := p.client.Get(ctx, endpoint+"?"+values.Encode(), pointLimit)
	if err != nil {
		return PointReading{}, err
	}
	return parseOpenMeteoCurrent(body)
}

// METAR returns the latest observation for an aerodrome.
func (p *Point) METAR(ctx context.Context, icao string) (StationReport, error) {
	body, err := p.client.Get(ctx, p.stationURL+"/api/data/metar?format=json&ids="+url.QueryEscape(icao), pointLimit)
	if err != nil {
		return StationReport{}, err
	}
	return parseMETAR(body)
}

// TAF returns the current forecast for an aerodrome.
func (p *Point) TAF(ctx context.Context, icao string) (StationReport, error) {
	body, err := p.client.Get(ctx, p.stationURL+"/api/data/taf?format=json&ids="+url.QueryEscape(icao), pointLimit)
	if err != nil {
		return StationReport{}, err
	}
	return parseTAF(body)
}
