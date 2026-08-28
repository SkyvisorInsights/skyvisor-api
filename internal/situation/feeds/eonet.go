package feeds

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/fetch"
)

const (
	eonetLayerID  = "eonet"
	eonetProvider = "eonet.gsfc.nasa.gov"
	eonetProduct  = "events"

	// eonetTTL bounds an event whose feed never marks it closed. EONET leaves
	// events open indefinitely, so without a ceiling a wildfire from last
	// season stays on the map forever. Matched to the query window: an event
	// older than that has already dropped out of the feed.
	eonetTTL = eonetWindowDays * 24 * time.Hour

	eonetInterval = time.Hour
	eonetTimeout  = 20 * time.Second
	eonetLimit    = 8 << 20
)

// eonetRequestLimit caps how many events are asked for.
//
// It exists to make truncation detectable rather than to bound the result: the
// query is already bounded by days, and a response that fills this limit means
// the window has grown past what one page returns.
const eonetRequestLimit = 1000

// eonetWindowDays bounds the query by recency.
//
// EONET has well over a thousand open events, many of them long-running, and
// asking for all of them returns a truncated page. Thirty days is complete in
// practice — around 130 events — and is the horizon over which a natural event
// still bears on movement.
const eonetWindowDays = 30

// DefaultEONETURL asks for recent open events only. Closed ones are filtered
// again in the mapper, because the parameter is a request and the filter is a
// guarantee.
var DefaultEONETURL = fmt.Sprintf(
	"https://eonet.gsfc.nasa.gov/api/v3/events?status=open&days=%d&limit=%d",
	eonetWindowDays, eonetRequestLimit)

// eonetCategories maps NASA's taxonomy onto ours.
//
// A wildfire is not a generic hazard: the rail groups by category, and
// collapsing everything into one bucket makes the grouping meaningless.
// Anything unrecognised becomes a hazard, which is the honest default for a
// natural event we have no better name for.
var eonetCategories = map[string]situation.Category{
	"wildfires":    situation.CategoryFire,
	"volcanoes":    situation.CategoryHazard,
	"severeStorms": situation.CategoryHazard,
	"floods":       situation.CategoryHazard,
	"drought":      situation.CategoryHazard,
	"dustHaze":     situation.CategoryAir,
	"seaLakeIce":   situation.CategoryHazard,
	"earthquakes":  situation.CategorySeismic,
	"landslides":   situation.CategoryHazard,
	"snow":         situation.CategoryHazard,
	"tempExtremes": situation.CategoryHazard,
	"manmade":      situation.CategoryHazard,
	"waterColor":   situation.CategoryHazard,
}

// eonetScores rank categories by how much they disrupt movement, which is the
// lens this product cares about.
var eonetScores = map[string]int{
	"severeStorms": 70,
	"volcanoes":    75,
	"wildfires":    55,
	"floods":       60,
	"landslides":   50,
	"dustHaze":     45,
	"seaLakeIce":   35,
	"snow":         35,
	"drought":      25,
	"tempExtremes": 25,
	"waterColor":   15,
	"manmade":      30,
}

type providerEONETEvent struct {
	ID         string                  `json:"id"`
	Title      string                  `json:"title"`
	Descr      string                  `json:"description"`
	Link       string                  `json:"link"`
	Closed     *string                 `json:"closed"`
	Categories []providerEONETCategory `json:"categories"`
	Geometry   []providerEONETGeometry `json:"geometry"`
	Sources    []struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	} `json:"sources"`
}

type providerEONETCategory struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type providerEONETGeometry struct {
	Type           string          `json:"type"`
	Coordinates    json.RawMessage `json:"coordinates"`
	Date           string          `json:"date"`
	MagnitudeValue *float64        `json:"magnitudeValue"`
	MagnitudeUnit  string          `json:"magnitudeUnit"`
}

// latestGeometry picks the most recent entry in an event's track.
//
// An event carries a history, not a position: one storm in a sixty-event
// sample had sixty-two entries. The current position is the latest by date,
// which is not reliably the last in the array.
func latestGeometry(entries []providerEONETGeometry) (providerEONETGeometry, time.Time, bool) {
	var (
		best     providerEONETGeometry
		bestTime time.Time
		found    bool
	)
	for _, entry := range entries {
		if len(entry.Coordinates) == 0 {
			continue
		}
		at, err := time.Parse(time.RFC3339, strings.TrimSpace(entry.Date))
		if err != nil {
			continue
		}
		at = at.UTC()
		if !found || at.After(bestTime) {
			best, bestTime, found = entry, at, true
		}
	}
	return best, bestTime, found
}

func parseEONET(body []byte) ([]situation.Observation, error) {
	return parseEONETAt(body, time.Now().UTC())
}

func parseEONETAt(body []byte, now time.Time) ([]situation.Observation, error) {
	var payload struct {
		Events []providerEONETEvent `json:"events"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode eonet: %w", err)
	}

	// This layer replaces its rows on every poll, which is only sound when the
	// feed is the complete current picture. A truncated page would delete
	// everything past the cut and re-add it next cycle, flapping the map and
	// churning the table. Failing loudly keeps the last good picture in place
	// instead, and the scheduler backs the layer off.
	if len(payload.Events) >= eonetRequestLimit {
		return nil, fmt.Errorf(
			"eonet returned %d events, filling the request limit: the feed is truncated and cannot be treated as complete",
			len(payload.Events))
	}

	observations := make([]situation.Observation, 0, len(payload.Events))
	for _, event := range payload.Events {
		// A closed event is over. Leaving it on the map draws attention away
		// from whatever is happening now.
		if event.Closed != nil && strings.TrimSpace(*event.Closed) != "" {
			continue
		}

		entry, observedAt, ok := latestGeometry(event.Geometry)
		if !ok {
			// Nothing to draw. Keeping it would put a marker at the origin,
			// which looks like real data rather than missing data.
			continue
		}

		// Passed through rather than rebuilt: EONET publishes points today and
		// documents polygons, and reconstructing coordinates by hand is exactly
		// what would break on the first polygon to arrive.
		geometry, err := json.Marshal(map[string]any{
			"type":        entry.Type,
			"coordinates": entry.Coordinates,
		})
		if err != nil {
			return nil, fmt.Errorf("encode eonet geometry: %w", err)
		}

		categoryID := ""
		categoryTitle := ""
		if len(event.Categories) > 0 {
			categoryID = event.Categories[0].ID
			categoryTitle = event.Categories[0].Title
		}

		category, ok := eonetCategories[categoryID]
		if !ok {
			category = situation.CategoryHazard
		}
		score, ok := eonetScores[categoryID]
		if !ok {
			score = 40
		}

		metrics := map[string]float64{"track_points": float64(len(event.Geometry))}
		if entry.MagnitudeValue != nil {
			metrics["magnitude"] = *entry.MagnitudeValue
		}

		attributes := map[string]string{}
		if categoryID != "" {
			attributes["event_type"] = categoryID
		}
		if categoryTitle != "" {
			attributes["category_label"] = categoryTitle
		}
		if unit := strings.TrimSpace(entry.MagnitudeUnit); unit != "" {
			attributes["magnitude_unit"] = unit
		}

		link := strings.TrimSpace(event.Link)
		if len(event.Sources) > 0 && strings.TrimSpace(event.Sources[0].URL) != "" {
			// The source is the authoritative page a reader can act on; the
			// EONET link is an API URL.
			link = strings.TrimSpace(event.Sources[0].URL)
		}

		observation := situation.Observation{
			LayerID:  eonetLayerID,
			SourceID: event.ID,
			Fingerprint: fingerprint(eonetLayerID, event.ID,
				observedAt.Format(time.RFC3339), string(geometry)),
			Category:      category,
			Severity:      severityForScore(score),
			SeverityScore: score,
			Headline:      strings.TrimSpace(event.Title),
			Summary:       strings.TrimSpace(event.Descr),
			Link:          link,
			Language:      "en",
			Geometry:      geometry,
			Metrics:       metrics,
			Attributes:    attributes,
			ObservedAt:    observedAt,
			ExpiresAt:     observedAt.Add(eonetTTL),
			Provenance: domain.SourceProvenance{
				Provider:   eonetProvider,
				Product:    eonetProduct,
				ObservedAt: observedAt,
				IngestedAt: now,
			},
		}
		observation.BBox, _ = situation.BBoxOf(observation.Geometry)

		observations = append(observations, observation)
	}
	return observations, nil
}

// severityForScore maps a 0..100 score onto the shared severity bands, so every
// feed uses one vocabulary regardless of how it arrived at the number.
func severityForScore(score int) situation.Severity {
	switch {
	case score >= 80:
		return situation.SeveritySevere
	case score >= 60:
		return situation.SeverityWarning
	case score >= 40:
		return situation.SeverityWatch
	case score >= 20:
		return situation.SeverityAdvisory
	default:
		return situation.SeverityInfo
	}
}

// EONET collects natural events from NASA's Earth Observatory.
type EONET struct {
	feedURL string
	client  *fetch.Client
}

func NewEONET(feedURL, userAgent string) *EONET {
	if feedURL == "" {
		feedURL = DefaultEONETURL
	}
	return &EONET{feedURL: feedURL, client: fetch.New(eonetTimeout, userAgent)}
}

func (e *EONET) Descriptor() situation.Descriptor {
	return situation.Descriptor{
		LayerID:  eonetLayerID,
		Label:    "Natural events",
		Category: situation.CategoryHazard,
		Kind:     situation.KindMap,
		Geometry: situation.GeometryPoint,
		Provider: eonetProvider,
		Product:  eonetProduct,
		Interval: eonetInterval,
		Timeout:  eonetTimeout,
		TTL:      eonetTTL,
		// The bounded open-events query is the complete current picture, so an
		// event that leaves it has closed or aged out and should leave the map
		// with it. parseEONET refuses a truncated page, which is the condition
		// that would make this unsafe.
		Replace:     true,
		MinPlan:     domain.PlanFree,
		Available:   true,
		Attribution: "NASA Earth Observatory Natural Event Tracker",
		Licence:     "public-domain",
	}
}

func (e *EONET) Collect(ctx context.Context, prev situation.State) (situation.Batch, error) {
	now := time.Now().UTC()

	result, err := e.client.GetConditional(ctx, e.feedURL, fetch.Validators{
		ETag:         prev.ETag,
		LastModified: prev.LastModified,
		ContentHash:  prev.ContentHash,
	}, eonetLimit)
	if err != nil {
		return situation.Batch{}, err
	}
	if result.NotModified {
		return situation.Batch{}, situation.ErrNotModified
	}

	observations, err := parseEONETAt(result.Body, now)
	if err != nil {
		return situation.Batch{}, err
	}

	return situation.Batch{
		LayerID:      eonetLayerID,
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

var _ situation.Collector = (*EONET)(nil)
