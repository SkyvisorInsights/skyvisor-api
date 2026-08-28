package feeds

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/fetch"
)

const (
	firmsLayerID  = "fire.firms"
	firmsProvider = "firms.modaps.eosdis.nasa.gov"
	firmsProduct  = "VIIRS_SNPP_NRT"

	// firmsTTL is how long a detection stays on the map. A satellite pass is
	// an instant, and a fire detected yesterday tells you little about now.
	firmsTTL = 24 * time.Hour

	firmsInterval = time.Hour
	firmsTimeout  = 60 * time.Second

	// firmsLimit is large: a global day of detections runs to several
	// megabytes during fire season.
	firmsLimit = 32 << 20
)

// DefaultFIRMSBaseURL is the public area endpoint.
const DefaultFIRMSBaseURL = "https://firms.modaps.eosdis.nasa.gov/api/area/csv"

// firmsColumn names the fields this parser looks for.
//
// Read by header name rather than by position, deliberately. The exact column
// layout could not be verified against the live service — it needs a free
// MAP_KEY nobody has registered here, and the API docs render their column list
// client-side — so depending on an order taken from memory would be a guess
// dressed as a fact. A positional parser that guesses wrong does not fail; it
// puts fires in the sea.
type firmsColumn struct {
	latitude   int
	longitude  int
	date       int
	timeOfDay  int
	frp        int
	confidence int
	brightness int
	satellite  int
	daynight   int
	country    int
}

func indexColumns(header []string) firmsColumn {
	columns := firmsColumn{
		latitude: -1, longitude: -1, date: -1, timeOfDay: -1,
		frp: -1, confidence: -1, brightness: -1, satellite: -1,
		daynight: -1, country: -1,
	}

	for index, raw := range header {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "latitude", "lat":
			columns.latitude = index
		case "longitude", "lon", "long":
			columns.longitude = index
		case "acq_date":
			columns.date = index
		case "acq_time":
			columns.timeOfDay = index
		case "frp":
			columns.frp = index
		case "confidence":
			columns.confidence = index
		// The brightness column is named for the band, which differs between
		// the VIIRS and MODIS products.
		case "bright_ti4", "brightness":
			columns.brightness = index
		case "satellite":
			columns.satellite = index
		case "daynight":
			columns.daynight = index
		case "country_id":
			columns.country = index
		}
	}
	return columns
}

func (c firmsColumn) at(record []string, index int) string {
	if index < 0 || index >= len(record) {
		return ""
	}
	return strings.TrimSpace(record[index])
}

// parseFIRMSTime combines the separate date and time columns.
//
// acq_time is HHMM with the leading zero often dropped, so "412" means 04:12.
// Read naively that is either 41:20 or a parse failure, and both lose a
// detection.
func parseFIRMSTime(date, clock string) (time.Time, error) {
	day, err := time.Parse("2006-01-02", strings.TrimSpace(date))
	if err != nil {
		return time.Time{}, fmt.Errorf("acq_date: %w", err)
	}

	padded := strings.TrimSpace(clock)
	if padded == "" {
		return day.UTC(), nil
	}
	for len(padded) < 4 {
		padded = "0" + padded
	}
	if len(padded) != 4 {
		return time.Time{}, fmt.Errorf("acq_time %q is not HHMM", clock)
	}

	hours, err := strconv.Atoi(padded[:2])
	if err != nil || hours > 23 {
		return time.Time{}, fmt.Errorf("acq_time %q has no readable hour", clock)
	}
	minutes, err := strconv.Atoi(padded[2:])
	if err != nil || minutes > 59 {
		return time.Time{}, fmt.Errorf("acq_time %q has no readable minute", clock)
	}

	return time.Date(day.Year(), day.Month(), day.Day(), hours, minutes, 0, 0, time.UTC), nil
}

// gradeFire scores a detection by fire radiative power, in megawatts.
//
// FRP is the only intensity signal the feed carries: a 500 MW detection is a
// front, a 2 MW one is a bonfire, and treating them alike makes the layer a
// scatter of identical dots.
func gradeFire(frp float64, hasFRP bool) (situation.Severity, int) {
	if !hasFRP {
		return situation.SeverityInfo, 10
	}
	switch {
	case frp >= 500:
		return situation.SeveritySevere, 90
	case frp >= 100:
		return situation.SeverityWarning, 70
	case frp >= 25:
		return situation.SeverityWatch, 50
	case frp >= 5:
		return situation.SeverityAdvisory, 30
	default:
		return situation.SeverityInfo, 15
	}
}

func parseFIRMS(body []byte) ([]situation.Observation, error) {
	return parseFIRMSAt(body, time.Now().UTC())
}

func parseFIRMSAt(body []byte, now time.Time) ([]situation.Observation, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil, fmt.Errorf("firms returned an empty body")
	}
	// The service answers a bad key with "Invalid MAP_KEY." and HTTP 200,
	// exactly as GDELT answers a bad query with prose.
	if !strings.Contains(strings.SplitN(trimmed, "\n", 2)[0], ",") {
		message := trimmed
		if len(message) > 200 {
			message = message[:200] + "…"
		}
		return nil, fmt.Errorf("firms refused the request: %s", message)
	}

	reader := csv.NewReader(strings.NewReader(trimmed))
	// Row width varies between products and the trailing line is often
	// truncated; per-row validation is what rejects bad data, not the width.
	reader.FieldsPerRecord = -1

	header, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("read firms header: %w", err)
	}

	columns := indexColumns(header)
	if columns.latitude < 0 || columns.longitude < 0 || columns.date < 0 {
		return nil, fmt.Errorf("firms csv has no latitude, longitude or acq_date column: %v", header)
	}

	observations := make([]situation.Observation, 0, 512)
	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			// A truncated final line is normal in a satellite feed. One bad
			// row costs one detection, not the pass.
			continue
		}

		latitude, errLat := strconv.ParseFloat(columns.at(record, columns.latitude), 64)
		longitude, errLon := strconv.ParseFloat(columns.at(record, columns.longitude), 64)
		if errLat != nil || errLon != nil {
			continue
		}

		observedAt, err := parseFIRMSTime(columns.at(record, columns.date), columns.at(record, columns.timeOfDay))
		if err != nil {
			continue
		}

		frp, frpErr := strconv.ParseFloat(columns.at(record, columns.frp), 64)
		hasFRP := frpErr == nil
		severity, score := gradeFire(frp, hasFRP)

		geometry, err := json.Marshal(map[string]any{
			"type":        "Point",
			"coordinates": []float64{longitude, latitude},
		})
		if err != nil {
			continue
		}

		metrics := map[string]float64{}
		if hasFRP {
			metrics["frp_mw"] = frp
		}
		if brightness, err := strconv.ParseFloat(columns.at(record, columns.brightness), 64); err == nil {
			metrics["brightness_k"] = brightness
		}

		attributes := map[string]string{}
		for key, index := range map[string]int{
			"confidence": columns.confidence,
			"satellite":  columns.satellite,
			"daynight":   columns.daynight,
			"country":    columns.country,
		} {
			if value := columns.at(record, index); value != "" {
				attributes[key] = value
			}
		}

		// The feed carries no identifier of its own, so identity is derived
		// from position and acquisition time. Two satellites detecting one fire
		// in the same minute collapse to a single row, which is the right
		// answer for a map.
		sourceID := fmt.Sprintf("%.4f,%.4f@%s", latitude, longitude, observedAt.Format("20060102T1504Z"))

		observation := situation.Observation{
			LayerID:       firmsLayerID,
			SourceID:      sourceID,
			Fingerprint:   fingerprint(firmsLayerID, sourceID, strconv.FormatFloat(frp, 'f', 2, 64)),
			Category:      situation.CategoryFire,
			Severity:      severity,
			SeverityScore: score,
			Headline:      firmsHeadline(frp, hasFRP, attributes["country"]),
			Link:          "https://firms.modaps.eosdis.nasa.gov/map/",
			Language:      "en",
			Geometry:      geometry,
			Metrics:       metrics,
			Attributes:    attributes,
			ObservedAt:    observedAt,
			ExpiresAt:     observedAt.Add(firmsTTL),
			Provenance: domain.SourceProvenance{
				Provider:   firmsProvider,
				Product:    firmsProduct,
				ObservedAt: observedAt,
				IngestedAt: now,
			},
		}
		observation.BBox, _ = situation.BBoxOf(observation.Geometry)

		observations = append(observations, observation)
	}
	return observations, nil
}

func firmsHeadline(frp float64, hasFRP bool, country string) string {
	headline := "Thermal anomaly"
	if hasFRP {
		headline = fmt.Sprintf("Thermal anomaly, %.0f MW", frp)
	}
	if country != "" {
		headline += " — " + country
	}
	return headline
}

// FIRMS collects satellite thermal anomalies from NASA's Fire Information for
// Resource Management System.
//
// Needs a free MAP_KEY. Without one the layer reports itself unavailable rather
// than failing, so an unconfigured deployment starts normally with a smaller
// catalogue.
type FIRMS struct {
	baseURL string
	mapKey  string
	client  *fetch.Client
}

func NewFIRMS(baseURL, mapKey, userAgent string) *FIRMS {
	if baseURL == "" {
		baseURL = DefaultFIRMSBaseURL
	}
	return &FIRMS{
		baseURL: baseURL,
		mapKey:  strings.TrimSpace(mapKey),
		client:  fetch.New(firmsTimeout, userAgent),
	}
}

func (f *FIRMS) Descriptor() situation.Descriptor {
	return situation.Descriptor{
		LayerID:  firmsLayerID,
		Label:    "Active fire detections",
		Category: situation.CategoryFire,
		Kind:     situation.KindMap,
		Geometry: situation.GeometryPoint,
		Provider: firmsProvider,
		Product:  firmsProduct,
		Interval: firmsInterval,
		Timeout:  firmsTimeout,
		TTL:      firmsTTL,
		// A rolling window of detections rather than the current state of the
		// world: one leaving the window has aged out, not been retracted.
		Replace: false,
		// Paid: the volume is large and the value is operational rather than
		// general interest. EONET already gives Free a wildfire layer.
		MinPlan:     domain.PlanPro,
		Available:   f.mapKey != "",
		Attribution: "NASA FIRMS",
		Licence:     "nasa-open-data-acknowledgement-required",
	}
}

// Configured reports whether a credential is present.
func (f *FIRMS) Configured() bool { return f.mapKey != "" }

func (f *FIRMS) Collect(ctx context.Context, prev situation.State) (situation.Batch, error) {
	if f.mapKey == "" {
		return situation.Batch{}, situation.ErrUnavailable
	}
	now := time.Now().UTC()

	url := fmt.Sprintf("%s/%s/%s/world/1", f.baseURL, f.mapKey, firmsProduct)
	result, err := f.client.GetConditional(ctx, url, fetch.Validators{
		ETag:         prev.ETag,
		LastModified: prev.LastModified,
		ContentHash:  prev.ContentHash,
	}, firmsLimit)
	if err != nil {
		return situation.Batch{}, err
	}
	if result.NotModified {
		return situation.Batch{}, situation.ErrNotModified
	}

	observations, err := parseFIRMSAt(result.Body, now)
	if err != nil {
		return situation.Batch{}, err
	}

	return situation.Batch{
		LayerID:      firmsLayerID,
		Observations: observations,
		State: situation.State{
			ETag:         result.Validators.ETag,
			LastModified: result.Validators.LastModified,
			ContentHash:  result.Validators.ContentHash,
			FetchedAt:    now,
		},
		ObservedAt: now,
	}, nil
}

var (
	_ situation.Collector    = (*FIRMS)(nil)
	_ situation.Credentialed = (*FIRMS)(nil)
)
