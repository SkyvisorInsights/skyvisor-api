package feeds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/fetch"
)

const (
	iSigmetLayerID  = "sigmet.intl"
	iSigmetProvider = "aviationweather.gov"
	iSigmetProduct  = "isigmet"

	// iSigmetFallbackTTL bounds a record whose validity window is missing, so
	// the reaper can still retire it.
	iSigmetFallbackTTL = 6 * time.Hour
)

// sigmetPoint is one vertex as aviationweather.gov sends it: named lon/lat,
// not a GeoJSON pair.
type sigmetPoint struct {
	Lon float64 `json:"lon"`
	Lat float64 `json:"lat"`
}

// sigmetRings decodes the provider's polymorphic "coords" field.
//
// A geom of AREA sends a flat [{lon,lat}, ...]; a geom of AREAS sends
// [[{lon,lat}, ...], ...]. Both arrive on the same field name, so this
// tolerates either and always yields a list of rings, in the same spirit as
// the flexibleString/flexibleTime helpers in internal/aviation.
type sigmetRings [][]sigmetPoint

func (r *sigmetRings) UnmarshalJSON(data []byte) error {
	var nested [][]sigmetPoint
	if err := json.Unmarshal(data, &nested); err == nil {
		*r = nested
		return nil
	}
	var flat []sigmetPoint
	if err := json.Unmarshal(data, &flat); err != nil {
		return fmt.Errorf("decode sigmet coords: %w", err)
	}
	*r = sigmetRings{flat}
	return nil
}

type providerISigmet struct {
	ICAOID        string      `json:"icaoId"`
	FirID         string      `json:"firId"`
	FirName       string      `json:"firName"`
	ReceiptTime   string      `json:"receiptTime"`
	ValidTimeFrom int64       `json:"validTimeFrom"`
	ValidTimeTo   int64       `json:"validTimeTo"`
	SeriesID      string      `json:"seriesId"`
	Hazard        string      `json:"hazard"`
	Qualifier     string      `json:"qualifier"`
	Base          *int        `json:"base"`
	Top           *int        `json:"top"`
	Dir           string      `json:"dir"`
	Spd           string      `json:"spd"`
	Chng          string      `json:"chng"`
	RawSigmet     string      `json:"rawSigmet"`
	Geom          string      `json:"geom"`
	Coords        sigmetRings `json:"coords"`
}

// hazardScores are the baseline urgency of each ICAO SIGMET phenomenon.
//
// Volcanic ash and tropical cyclones close airspace outright; embedded
// thunderstorms and turbulence are routed around. Flattening them to one band
// would leave the map undifferentiated exactly where it matters most.
var hazardScores = map[string]int{
	"VA":   90, // volcanic ash
	"TC":   85, // tropical cyclone
	"TS":   60, // thunderstorm
	"ICE":  50, // severe icing
	"TURB": 45, // severe turbulence
	"MTW":  35, // mountain wave
}

// qualifierAdjustments nudge the baseline by the coverage or intensity word.
// Unknown qualifiers score zero: VA records carry the volcano name in this
// field rather than an intensity, and a volcano must not read as an intensifier.
var qualifierAdjustments = map[string]int{
	"SEV":  15,
	"FRQ":  10,
	"EMBD": 5,
	"OCNL": -5,
	"ISOL": -10,
}

const (
	hazardDefaultScore = 30
	scoreMin           = 1
	scoreMax           = 100
)

func gradeISigmet(hazard, qualifier string) (situation.Severity, int) {
	score, ok := hazardScores[strings.ToUpper(strings.TrimSpace(hazard))]
	if !ok {
		score = hazardDefaultScore
	}
	score += qualifierAdjustments[strings.ToUpper(strings.TrimSpace(qualifier))]
	score = min(max(score, scoreMin), scoreMax)

	switch {
	case score >= 80:
		return situation.SeveritySevere, score
	case score >= 60:
		return situation.SeverityWarning, score
	case score >= 40:
		return situation.SeverityWatch, score
	case score >= 20:
		return situation.SeverityAdvisory, score
	default:
		return situation.SeverityInfo, score
	}
}

// sourceID identifies a SIGMET across polls.
//
// Issuing station, FIR, series and validity look sufficient but collide in the
// live feed, where a station retransmits the same series for two sub-regions.
// The raw bulletin is unique on its own, so a short digest of it disambiguates
// without making the key unreadable. A colliding key would silently drop
// observations, because the store upserts on (layer_id, source_id).
func sourceID(record providerISigmet) string {
	digest := sha256.Sum256([]byte(record.RawSigmet))
	return strings.Join([]string{
		record.ICAOID,
		record.FirID,
		record.SeriesID,
		strconv.FormatInt(record.ValidTimeFrom, 10),
		record.Hazard,
		hex.EncodeToString(digest[:])[:8],
	}, "|")
}

func fingerprint(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:])
}

func headline(record providerISigmet) string {
	phenomenon := strings.TrimSpace(record.Qualifier + " " + record.Hazard)
	if phenomenon == "" {
		phenomenon = "SIGMET"
	}
	region := strings.TrimSpace(record.FirName)
	if region == "" {
		region = strings.TrimSpace(record.FirID)
	}
	if region == "" {
		return phenomenon
	}
	return phenomenon + " \u2014 " + region
}

func epochToUTC(seconds int64) time.Time {
	if seconds == 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}

// closeRing appends the first vertex when the provider omitted it. GeoJSON
// requires linear rings to be closed and roughly one SIGMET in seven arrives
// open, which renderers show as a torn polygon rather than an error.
func closeRing(ring [][2]float64) [][2]float64 {
	if len(ring) < 2 || ring[0] == ring[len(ring)-1] {
		return ring
	}
	return append(ring, ring[0])
}

func ringsToGeoJSON(rings sigmetRings) (json.RawMessage, error) {
	converted := make([][][2]float64, 0, len(rings))
	for _, ring := range rings {
		if len(ring) < 3 {
			continue
		}
		points := make([][2]float64, 0, len(ring)+1)
		for _, point := range ring {
			points = append(points, [2]float64{point.Lon, point.Lat})
		}
		converted = append(converted, closeRing(points))
	}
	if len(converted) == 0 {
		return nil, nil
	}

	geometry := struct {
		Type        string `json:"type"`
		Coordinates any    `json:"coordinates"`
	}{Type: "Polygon", Coordinates: converted}

	// Several disjoint areas under one SIGMET are a MultiPolygon, where each
	// area is its own single-ring polygon rather than a ring of one polygon —
	// nesting them the other way would render the rest as holes.
	if len(converted) > 1 {
		multi := make([][][][2]float64, 0, len(converted))
		for _, ring := range converted {
			multi = append(multi, [][][2]float64{ring})
		}
		geometry.Type = "MultiPolygon"
		geometry.Coordinates = multi
	}

	return json.Marshal(geometry)
}

func parseISigmet(body []byte) ([]situation.Observation, error) {
	return parseISigmetAt(body, time.Now().UTC())
}

func parseISigmetAt(body []byte, now time.Time) ([]situation.Observation, error) {
	var records []providerISigmet
	if err := json.Unmarshal(body, &records); err != nil {
		return nil, fmt.Errorf("decode isigmet: %w", err)
	}

	observations := make([]situation.Observation, 0, len(records))
	for _, record := range records {
		geometry, err := ringsToGeoJSON(record.Coords)
		if err != nil {
			return nil, err
		}
		severity, score := gradeISigmet(record.Hazard, record.Qualifier)

		validFrom := epochToUTC(record.ValidTimeFrom)
		validTo := epochToUTC(record.ValidTimeTo)

		// receiptTime is when the bulletin reached the provider, which is the
		// closest thing this feed offers to an observation time.
		observedAt, err := time.Parse(time.RFC3339, record.ReceiptTime)
		if err != nil {
			observedAt = validFrom
		}
		observedAt = observedAt.UTC()

		expiresAt := validTo
		if expiresAt.IsZero() {
			expiresAt = observedAt.Add(iSigmetFallbackTTL)
		}

		metrics := map[string]float64{}
		if record.Top != nil {
			metrics["top_ft"] = float64(*record.Top)
		}
		if record.Base != nil {
			metrics["base_ft"] = float64(*record.Base)
		}
		if speed, err := strconv.ParseFloat(strings.TrimSpace(record.Spd), 64); err == nil {
			metrics["speed_kt"] = speed
		}

		attributes := map[string]string{
			"hazard": strings.TrimSpace(record.Hazard),
			"icao":   strings.TrimSpace(record.ICAOID),
			"fir":    strings.TrimSpace(record.FirID),
			"series": strings.TrimSpace(record.SeriesID),
		}
		for key, value := range map[string]string{
			"qualifier": record.Qualifier,
			"fir_name":  record.FirName,
			"direction": record.Dir,
			"change":    record.Chng,
		} {
			if trimmed := strings.TrimSpace(value); trimmed != "" && trimmed != "-" {
				attributes[key] = trimmed
			}
		}

		box, _ := situation.BBoxOf(geometry)

		id := sourceID(record)
		observations = append(observations, situation.Observation{
			LayerID:       iSigmetLayerID,
			SourceID:      id,
			Fingerprint:   fingerprint(iSigmetLayerID, id, record.RawSigmet, string(geometry)),
			Category:      situation.CategoryHazard,
			Severity:      severity,
			SeverityScore: score,
			Headline:      headline(record),
			Summary:       strings.TrimSpace(record.RawSigmet),
			Link:          "https://aviationweather.gov/data/isigmet/",
			Language:      "en",
			Geometry:      geometry,
			BBox:          box,
			Metrics:       metrics,
			Attributes:    attributes,
			ValidFrom:     validFrom,
			ValidTo:       validTo,
			ObservedAt:    observedAt,
			ExpiresAt:     expiresAt,
			Provenance: domain.SourceProvenance{
				Provider:   iSigmetProvider,
				Product:    iSigmetProduct,
				ObservedAt: observedAt,
				IngestedAt: now,
			},
		})
	}
	return observations, nil
}

// DefaultAviationWeatherBaseURL is the public NOAA aviation weather service.
const DefaultAviationWeatherBaseURL = "https://aviationweather.gov"

const (
	iSigmetInterval = 5 * time.Minute
	iSigmetTimeout  = 12 * time.Second
	iSigmetLimit    = 4 << 20
)

// AviationWeather collects international SIGMETs from NOAA.
//
// The service is US federal public domain and needs no credential, which is
// why this is the first layer: it exercises polygons, validity windows and
// severity grading without any signup standing between the code and real data.
//
// A caveat measured against the live service on 2026-08-28: it sends an ETag
// but ignores If-None-Match, answering 200 with the full 111 KB body rather
// than 304. The conditional request is still sent — it costs one header and
// the behaviour may change — but on this feed it is the body hash that does
// the work, skipping the parse and the write when nothing has moved. Feeds
// that do honour conditional requests (USGS via Last-Modified, GDACS via
// ETag) save the transfer as well.
type AviationWeather struct {
	baseURL string
	client  *fetch.Client
}

func NewAviationWeather(baseURL, userAgent string) *AviationWeather {
	if baseURL == "" {
		baseURL = DefaultAviationWeatherBaseURL
	}
	return &AviationWeather{
		baseURL: strings.TrimRight(baseURL, "/"),
		client:  fetch.New(iSigmetTimeout, userAgent),
	}
}

func (a *AviationWeather) Descriptor() situation.Descriptor {
	return situation.Descriptor{
		LayerID:  iSigmetLayerID,
		Label:    "SIGMET (international)",
		Category: situation.CategoryHazard,
		Kind:     situation.KindMap,
		Geometry: situation.GeometryPolygon,
		Provider: iSigmetProvider,
		Product:  iSigmetProduct,
		Interval: iSigmetInterval,
		Timeout:  iSigmetTimeout,
		TTL:      iSigmetFallbackTTL,
		// The feed publishes every SIGMET currently in force, so one absent
		// from a batch has been cancelled and must be deleted, not expired.
		Replace:     true,
		MinPlan:     domain.PlanFree,
		Available:   true,
		Attribution: "NOAA Aviation Weather Center",
		Licence:     "public-domain",
	}
}

func (a *AviationWeather) Collect(ctx context.Context, prev situation.State) (situation.Batch, error) {
	now := time.Now().UTC()

	result, err := a.client.GetConditional(ctx, a.baseURL+"/api/data/isigmet?format=json",
		fetch.Validators{
			ETag:         prev.ETag,
			LastModified: prev.LastModified,
			ContentHash:  prev.ContentHash,
		}, iSigmetLimit)
	if err != nil {
		return situation.Batch{}, err
	}

	// Nothing changed, so there is nothing to parse or write. Reported as a
	// sentinel rather than an empty batch: an empty batch on a replace-mode
	// feed would delete every live SIGMET.
	if result.NotModified {
		return situation.Batch{}, situation.ErrNotModified
	}

	observations, err := parseISigmetAt(result.Body, now)
	if err != nil {
		return situation.Batch{}, err
	}

	return situation.Batch{
		LayerID:      iSigmetLayerID,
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

var _ situation.Collector = (*AviationWeather)(nil)
