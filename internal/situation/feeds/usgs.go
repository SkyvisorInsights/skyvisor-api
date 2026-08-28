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
	usgsProvider = "earthquake.usgs.gov"

	// USGSNotableLayerID is the free layer: magnitude 4.5 and up, which is
	// roughly fifteen events a day worldwide — quakes people feel and news
	// reports.
	USGSNotableLayerID = "quake.usgs.m45"

	// USGSDetailedLayerID is the paid layer: everything from magnitude 2.5 up,
	// around forty-five events a day.
	USGSDetailedLayerID = "quake.usgs.m25"

	// usgsTTL bounds an event that has no validity window of its own. A quake
	// is instantaneous; how long it stays on the map is a product decision,
	// not something the feed tells us.
	usgsTTL = 24 * time.Hour

	usgsInterval = 5 * time.Minute
	usgsTimeout  = 12 * time.Second
	usgsLimit    = 8 << 20
)

const usgsFeedBase = "https://earthquake.usgs.gov/earthquakes/feed/v1.0/summary/"

// DefaultUSGSNotableFeedURL is magnitude 4.5 and up.
//
// Deliberately not USGS's own "significant" feed, which sounded like the right
// choice and is not: it classifies on impact rather than magnitude and is
// empty on most days — measured 0 events for the day and 3 for the week
// against 15 a day at M4.5. A free layer that is usually blank teaches people
// the map is broken.
const DefaultUSGSNotableFeedURL = usgsFeedBase + "4.5_day.geojson"

// DefaultUSGSDetailedFeedURL is magnitude 2.5 and up.
//
// Chosen over the all-quakes feed deliberately: that one runs to thousands of
// events a day, almost all imperceptible, and burying six real events among
// four thousand microquakes makes a layer useless rather than thorough.
const DefaultUSGSDetailedFeedURL = usgsFeedBase + "2.5_day.geojson"

type providerQuake struct {
	ID       string `json:"id"`
	Geometry struct {
		Type        string    `json:"type"`
		Coordinates []float64 `json:"coordinates"`
	} `json:"geometry"`
	Properties struct {
		Mag     *float64 `json:"mag"`
		Place   string   `json:"place"`
		Title   string   `json:"title"`
		URL     string   `json:"url"`
		Time    int64    `json:"time"`
		Updated int64    `json:"updated"`
		Alert   string   `json:"alert"`
		Tsunami int      `json:"tsunami"`
		MagType string   `json:"magType"`
		Type    string   `json:"type"`
		Sig     int      `json:"sig"`
	} `json:"properties"`
}

// gradeQuake scores an event by magnitude.
//
// The Richter-style scale is logarithmic, so the bands are not evenly spaced:
// the step from 5 to 6 matters far more than the step from 2 to 3, and a linear
// mapping would make almost every event look mild.
func gradeQuake(magnitude float64, hasMagnitude bool) (situation.Severity, int) {
	if !hasMagnitude {
		// Published before the magnitude is computed. Real, but nothing yet
		// justifies ranking it above anything else.
		return situation.SeverityInfo, 10
	}

	switch {
	case magnitude >= 7:
		return situation.SeveritySevere, 100
	case magnitude >= 6:
		return situation.SeveritySevere, 85
	case magnitude >= 5:
		return situation.SeverityWarning, 65
	case magnitude >= 4:
		return situation.SeverityWatch, 45
	case magnitude >= 3:
		return situation.SeverityAdvisory, 25
	default:
		return situation.SeverityInfo, 12
	}
}

// epochMillisToUTC converts USGS timestamps.
//
// Milliseconds, where aviationweather sends seconds. Reading the wrong unit
// puts every event in 1970 or the year 58000, and because an absurd time sorts
// to one end of the rail it reads as a ranking bug rather than a parsing one.
func epochMillisToUTC(millis int64) time.Time {
	if millis == 0 {
		return time.Time{}
	}
	return time.UnixMilli(millis).UTC()
}

func parseUSGS(body []byte) ([]situation.Observation, error) {
	return parseUSGSFor(USGSDetailedLayerID, "2.5_day", body)
}

// parseUSGSFor maps a feed into observations tagged for one layer.
//
// The layer is a parameter because both USGS layers share this parser, and a
// significant quake appears in both feeds. Tagging is what keeps them from
// writing to the same rows and overwriting each other every cycle.
func parseUSGSFor(layerID, product string, body []byte) ([]situation.Observation, error) {
	return parseUSGSAt(layerID, product, body, time.Now().UTC())
}

func parseUSGSAt(layerID, product string, body []byte, now time.Time) ([]situation.Observation, error) {
	var payload struct {
		Features []providerQuake `json:"features"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode usgs: %w", err)
	}

	observations := make([]situation.Observation, 0, len(payload.Features))
	for _, record := range payload.Features {
		if len(record.Geometry.Coordinates) < 2 {
			continue
		}

		magnitude, hasMagnitude := 0.0, record.Properties.Mag != nil
		if hasMagnitude {
			magnitude = *record.Properties.Mag
		}
		severity, score := gradeQuake(magnitude, hasMagnitude)

		observedAt := epochMillisToUTC(record.Properties.Time)
		if observedAt.IsZero() {
			continue
		}

		// Rebuilt rather than passed through: the source position carries a
		// third ordinate for depth, which belongs in metrics where the map can
		// size by it, not in a coordinate a renderer may read as altitude.
		longitude, latitude := record.Geometry.Coordinates[0], record.Geometry.Coordinates[1]
		geometry, err := json.Marshal(map[string]any{
			"type":        "Point",
			"coordinates": []float64{longitude, latitude},
		})
		if err != nil {
			return nil, fmt.Errorf("encode usgs geometry: %w", err)
		}

		metrics := map[string]float64{}
		if hasMagnitude {
			metrics["magnitude"] = magnitude
		}
		if len(record.Geometry.Coordinates) > 2 {
			metrics["depth_km"] = record.Geometry.Coordinates[2]
		}
		if record.Properties.Sig > 0 {
			metrics["significance"] = float64(record.Properties.Sig)
		}

		attributes := map[string]string{"event_type": strings.TrimSpace(record.Properties.Type)}
		if alert := strings.TrimSpace(record.Properties.Alert); alert != "" {
			attributes["alert_level"] = alert
		}
		if magType := strings.TrimSpace(record.Properties.MagType); magType != "" {
			attributes["magnitude_type"] = magType
		}
		if record.Properties.Tsunami != 0 {
			attributes["tsunami"] = "true"
		}

		headline := strings.TrimSpace(record.Properties.Title)
		if headline == "" {
			headline = strings.TrimSpace(record.Properties.Place)
		}

		observation := situation.Observation{
			LayerID:  layerID,
			SourceID: record.ID,
			// The revision time is part of the identity: USGS refines
			// magnitude and location for hours after an event, and a
			// fingerprint that ignored it would pin the first estimate forever.
			Fingerprint: fingerprint(layerID, record.ID,
				fmt.Sprintf("%d|%g|%v", record.Properties.Updated, magnitude, hasMagnitude)),
			Category:      situation.CategorySeismic,
			Severity:      severity,
			SeverityScore: score,
			Headline:      headline,
			Summary:       strings.TrimSpace(record.Properties.Place),
			Link:          strings.TrimSpace(record.Properties.URL),
			Language:      "en",
			Geometry:      geometry,
			Metrics:       metrics,
			Attributes:    attributes,
			ObservedAt:    observedAt,
			ExpiresAt:     observedAt.Add(usgsTTL),
			Provenance: domain.SourceProvenance{
				Provider:   usgsProvider,
				Product:    product,
				ObservedAt: observedAt,
				IngestedAt: now,
			},
		}
		observation.BBox, _ = situation.BBoxOf(observation.Geometry)

		observations = append(observations, observation)
	}
	return observations, nil
}

// USGS collects earthquakes from the United States Geological Survey.
//
// Two instances ship: a free layer at magnitude 4.5 and up, and a paid layer
// from 2.5 up. Two layers rather than one gated feed so a Free account still
// sees the earthquakes people feel, and so a lapsed Pro subscription narrows
// the picture instead of emptying it.
type USGS struct {
	layerID string
	label   string
	product string
	feedURL string
	minPlan domain.Plan
	client  *fetch.Client
}

// NewUSGSNotable builds the free layer.
func NewUSGSNotable(feedURL, userAgent string) *USGS {
	if feedURL == "" {
		feedURL = DefaultUSGSNotableFeedURL
	}
	return &USGS{
		layerID: USGSNotableLayerID,
		label:   "Earthquakes (M4.5+)",
		product: "4.5_day",
		feedURL: feedURL,
		minPlan: domain.PlanFree,
		client:  fetch.New(usgsTimeout, userAgent),
	}
}

// NewUSGSDetailed builds the paid layer.
func NewUSGSDetailed(feedURL, userAgent string) *USGS {
	if feedURL == "" {
		feedURL = DefaultUSGSDetailedFeedURL
	}
	return &USGS{
		layerID: USGSDetailedLayerID,
		label:   "Earthquakes (M2.5+)",
		product: "2.5_day",
		feedURL: feedURL,
		minPlan: domain.PlanPro,
		client:  fetch.New(usgsTimeout, userAgent),
	}
}

func (u *USGS) Descriptor() situation.Descriptor {
	return situation.Descriptor{
		LayerID:  u.layerID,
		Label:    u.label,
		Category: situation.CategorySeismic,
		Kind:     situation.KindMap,
		Geometry: situation.GeometryPoint,
		Provider: usgsProvider,
		Product:  u.product,
		Interval: usgsInterval,
		Timeout:  usgsTimeout,
		TTL:      usgsTTL,
		// A rolling window rather than the current state of the world: an event
		// leaving it has aged out, not been retracted, and deleting on that
		// basis would erase quakes still inside our own TTL.
		Replace:     false,
		MinPlan:     u.minPlan,
		Available:   true,
		Attribution: "U.S. Geological Survey",
		Licence:     "public-domain",
	}
}

func (u *USGS) Collect(ctx context.Context, prev situation.State) (situation.Batch, error) {
	now := time.Now().UTC()

	result, err := u.client.GetConditional(ctx, u.feedURL, fetch.Validators{
		ETag:         prev.ETag,
		LastModified: prev.LastModified,
		ContentHash:  prev.ContentHash,
	}, usgsLimit)
	if err != nil {
		return situation.Batch{}, err
	}
	// USGS honours If-Modified-Since, so a quiet five-minute cycle costs a 304
	// and no body at all.
	if result.NotModified {
		return situation.Batch{}, situation.ErrNotModified
	}

	observations, err := parseUSGSAt(u.layerID, u.product, result.Body, now)
	if err != nil {
		return situation.Batch{}, err
	}

	return situation.Batch{
		LayerID:      u.layerID,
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

var _ situation.Collector = (*USGS)(nil)
