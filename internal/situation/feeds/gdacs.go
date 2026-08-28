package feeds

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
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
	gdacsLayerID  = "gdacs"
	gdacsProvider = "gdacs.org"
	gdacsProduct  = "rss"

	// gdacsTTL bounds an event whose end date the feed never fills in.
	gdacsTTL = 14 * 24 * time.Hour

	gdacsInterval = 15 * time.Minute
	gdacsTimeout  = 30 * time.Second

	// gdacsLimit is generous: the feed runs to roughly 1.5 MB and grows during
	// a busy disaster season.
	gdacsLimit = 16 << 20
)

// DefaultGDACSURL is the global RSS feed.
//
// The JSON API would be preferable but its event-type parameter is
// undocumented and rejected every spelling tried on 2026-08-27, so RSS is the
// only usable shape. There is no fallback if it changes.
const DefaultGDACSURL = "https://www.gdacs.org/xml/rss.xml"

// The struct tags below carry XML namespace URIs in full. encoding/xml matches
// on the URI rather than the prefix, and a wrong or missing one produces a
// silently empty field rather than an error — the single most likely way this
// parser breaks. They cannot be extracted into constants because struct tags
// must be literals.

type gdacsItem struct {
	Title string `xml:"title"`
	Link  string `xml:"link"`
	GUID  string `xml:"guid"`
	Descr string `xml:"description"`

	Lat  string `xml:"http://www.w3.org/2003/01/geo/wgs84_pos# Point>lat"`
	Long string `xml:"http://www.w3.org/2003/01/geo/wgs84_pos# Point>long"`

	BBox       string `xml:"http://www.gdacs.org bbox"`
	EventType  string `xml:"http://www.gdacs.org eventtype"`
	EventID    string `xml:"http://www.gdacs.org eventid"`
	AlertLevel string `xml:"http://www.gdacs.org alertlevel"`
	AlertScore string `xml:"http://www.gdacs.org alertscore"`
	IsCurrent  string `xml:"http://www.gdacs.org iscurrent"`
	FromDate   string `xml:"http://www.gdacs.org fromdate"`
	ToDate     string `xml:"http://www.gdacs.org todate"`
	Country    string `xml:"http://www.gdacs.org country"`
	Version    string `xml:"http://www.gdacs.org version"`

	Severity struct {
		Unit  string `xml:"unit,attr"`
		Value string `xml:"value,attr"`
		Text  string `xml:",chardata"`
	} `xml:"http://www.gdacs.org severity"`

	Population struct {
		Unit  string `xml:"unit,attr"`
		Value string `xml:"value,attr"`
	} `xml:"http://www.gdacs.org population"`
}

// gdacsCategories map GDACS event types onto ours. A wildfire is not a generic
// hazard and an earthquake is not a fire; the rail groups on this.
var gdacsCategories = map[string]situation.Category{
	"EQ": situation.CategorySeismic,
	"WF": situation.CategoryFire,
	"TC": situation.CategoryHazard,
	"FL": situation.CategoryHazard,
	"DR": situation.CategoryHazard,
	"VO": situation.CategoryHazard,
	"TS": situation.CategoryHazard,
}

// gdacsAlertScores rank by GDACS's own alert level.
//
// Alert level is their assessment of humanitarian impact and is the only
// ranking signal comparable across floods, fires and earthquakes — a magnitude
// means nothing next to a hectare burned.
var gdacsAlertScores = map[string]int{
	"red":    95,
	"orange": 65,
	"green":  25,
}

func gdacsSeverity(alertLevel string) (situation.Severity, int) {
	score, ok := gdacsAlertScores[strings.ToLower(strings.TrimSpace(alertLevel))]
	if !ok {
		score = 20
	}
	return severityForScore(score), score
}

// parseGDACSBBox reads GDACS's bounding box.
//
// Ordered lonmin lonmax latmin latmax, which is not the order used anywhere
// else in this codebase. Reading it positionally as minLon minLat maxLon maxLat
// puts a Chinese earthquake's box across the equator, and viewport queries then
// silently miss it.
func parseGDACSBBox(raw string) (situation.BBox, bool) {
	parts := strings.Fields(strings.TrimSpace(raw))
	if len(parts) != 4 {
		return situation.BBox{}, false
	}

	values := make([]float64, 4)
	for index, part := range parts {
		value, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return situation.BBox{}, false
		}
		values[index] = value
	}
	return situation.BBox{
		MinLon: values[0], MaxLon: values[1],
		MinLat: values[2], MaxLat: values[3],
	}, true
}

func parseGDACS(body []byte) ([]situation.Observation, error) {
	return parseGDACSAt(body, time.Now().UTC())
}

func parseGDACSAt(body []byte, now time.Time) ([]situation.Observation, error) {
	// Streamed item by item rather than unmarshalled whole: the feed is around
	// 1.5 MB, and decoding per item is what lets one malformed entry cost one
	// entry instead of the batch.
	decoder := xml.NewDecoder(bytes.NewReader(body))

	observations := make([]situation.Observation, 0, 512)
	sawChannel := false

	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read gdacs feed: %w", err)
		}

		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local == "channel" {
			sawChannel = true
			continue
		}
		if start.Name.Local != "item" {
			continue
		}

		var item gdacsItem
		if err := decoder.DecodeElement(&item, &start); err != nil {
			// GDACS changes shape without notice and there is no fallback
			// source, so a bad item is skipped rather than fatal.
			continue
		}
		observation, ok := mapGDACSItem(item, now)
		if !ok {
			continue
		}
		observations = append(observations, observation)
	}

	// An HTML error page parses as valid XML with no channel and no items, so
	// "no error" is not enough to call it the feed. Accepting it as empty would
	// clear every disaster from the map on the next replace-mode write.
	if !sawChannel {
		return nil, fmt.Errorf("gdacs response is not an RSS feed")
	}
	return observations, nil
}

func mapGDACSItem(item gdacsItem, now time.Time) (situation.Observation, bool) {
	// Recently-ended events stay in the feed flagged not current. This layer
	// replaces its rows, so including them would put finished disasters back on
	// the map every cycle.
	if strings.EqualFold(strings.TrimSpace(item.IsCurrent), "false") {
		return situation.Observation{}, false
	}

	latitude, errLat := strconv.ParseFloat(strings.TrimSpace(item.Lat), 64)
	longitude, errLon := strconv.ParseFloat(strings.TrimSpace(item.Long), 64)
	if errLat != nil || errLon != nil {
		return situation.Observation{}, false
	}

	observedAt, err := time.Parse(time.RFC1123, strings.TrimSpace(item.FromDate))
	if err != nil {
		return situation.Observation{}, false
	}
	observedAt = observedAt.UTC()

	guid := strings.TrimSpace(item.GUID)
	if guid == "" {
		return situation.Observation{}, false
	}

	geometry, err := json.Marshal(map[string]any{
		"type":        "Point",
		"coordinates": []float64{longitude, latitude},
	})
	if err != nil {
		return situation.Observation{}, false
	}

	eventType := strings.ToUpper(strings.TrimSpace(item.EventType))
	category, ok := gdacsCategories[eventType]
	if !ok {
		category = situation.CategoryHazard
	}
	severity, score := gdacsSeverity(item.AlertLevel)

	metrics := map[string]float64{}
	if value, err := strconv.ParseFloat(strings.TrimSpace(item.Severity.Value), 64); err == nil {
		metrics["severity"] = value
	}
	if value, err := strconv.ParseFloat(strings.TrimSpace(item.Population.Value), 64); err == nil {
		metrics["population_affected"] = value
	}
	if value, err := strconv.ParseFloat(strings.TrimSpace(item.AlertScore), 64); err == nil {
		metrics["alert_score"] = value
	}

	attributes := map[string]string{
		"event_type":  eventType,
		"alert_level": strings.TrimSpace(item.AlertLevel),
	}
	for key, value := range map[string]string{
		"country":       item.Country,
		"severity_unit": item.Severity.Unit,
		"event_id":      item.EventID,
	} {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			attributes[key] = trimmed
		}
	}

	expiresAt := observedAt.Add(gdacsTTL)
	if toDate, err := time.Parse(time.RFC1123, strings.TrimSpace(item.ToDate)); err == nil {
		if end := toDate.UTC().Add(gdacsTTL); end.After(expiresAt) {
			expiresAt = end
		}
	}

	observation := situation.Observation{
		LayerID:  gdacsLayerID,
		SourceID: guid,
		// Version and alert level are part of the identity: GDACS revises an
		// event's assessment as it develops, and a fingerprint ignoring that
		// would pin the first estimate forever.
		Fingerprint: fingerprint(gdacsLayerID, guid,
			strings.TrimSpace(item.Version), strings.TrimSpace(item.AlertLevel),
			strings.TrimSpace(item.Severity.Value)),
		Category:      category,
		Severity:      severity,
		SeverityScore: score,
		Headline:      strings.TrimSpace(item.Title),
		Summary:       strings.TrimSpace(item.Descr),
		Link:          strings.TrimSpace(item.Link),
		Language:      "en",
		Geometry:      geometry,
		Metrics:       metrics,
		Attributes:    attributes,
		ObservedAt:    observedAt,
		ExpiresAt:     expiresAt,
		Provenance: domain.SourceProvenance{
			Provider:   gdacsProvider,
			Product:    gdacsProduct,
			ObservedAt: observedAt,
			IngestedAt: now,
		},
	}

	// The feed's own bounding box is the affected area, which is far more
	// useful than a box around the epicentre. Falls back to the point when it
	// is missing or unreadable.
	if box, ok := parseGDACSBBox(item.BBox); ok {
		observation.BBox = box
	} else {
		observation.BBox, _ = situation.BBoxOf(observation.Geometry)
	}

	return observation, true
}

// GDACS collects active disasters from the Global Disaster Alert and
// Coordination System, run by the European Commission and the UN.
type GDACS struct {
	feedURL string
	client  *fetch.Client
}

func NewGDACS(feedURL, userAgent string) *GDACS {
	if feedURL == "" {
		feedURL = DefaultGDACSURL
	}
	return &GDACS{feedURL: feedURL, client: fetch.New(gdacsTimeout, userAgent)}
}

func (g *GDACS) Descriptor() situation.Descriptor {
	return situation.Descriptor{
		LayerID:  gdacsLayerID,
		Label:    "Disaster alerts",
		Category: situation.CategoryHazard,
		Kind:     situation.KindMap,
		Geometry: situation.GeometryPoint,
		Provider: gdacsProvider,
		Product:  gdacsProduct,
		Interval: gdacsInterval,
		Timeout:  gdacsTimeout,
		TTL:      gdacsTTL,
		// The feed is the current set of active disasters, so an event that
		// leaves it has ended and should leave the map with it.
		Replace:     true,
		MinPlan:     domain.PlanFree,
		Available:   true,
		Attribution: "GDACS — European Commission and UN OCHA",
		Licence:     "CC-BY-4.0",
	}
}

func (g *GDACS) Collect(ctx context.Context, prev situation.State) (situation.Batch, error) {
	now := time.Now().UTC()

	result, err := g.client.GetConditional(ctx, g.feedURL, fetch.Validators{
		ETag:         prev.ETag,
		LastModified: prev.LastModified,
		ContentHash:  prev.ContentHash,
	}, gdacsLimit)
	if err != nil {
		return situation.Batch{}, err
	}
	// GDACS honours conditional requests, which matters more here than
	// anywhere else: an unchanged poll saves 1.5 MB rather than a few kilobytes.
	if result.NotModified {
		return situation.Batch{}, situation.ErrNotModified
	}

	observations, err := parseGDACSAt(result.Body, now)
	if err != nil {
		return situation.Batch{}, err
	}

	return situation.Batch{
		LayerID:      gdacsLayerID,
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

var _ situation.Collector = (*GDACS)(nil)
