package feeds

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/fetch"
)

const (
	acledLayerID  = "conflict.acled"
	acledProvider = "acleddata.com"
	acledProduct  = "acled-read"

	acledTTL      = 30 * 24 * time.Hour
	acledInterval = 6 * time.Hour
	acledTimeout  = 60 * time.Second
	acledLimit    = 32 << 20

	// acledWindowDays bounds the query. The archive runs to the 1990s and a
	// map cares about now.
	acledWindowDays = 14
)

// DefaultACLEDBaseURL is the read endpoint.
const DefaultACLEDBaseURL = "https://api.acleddata.com/acled/read"

// acledScores rank event types by how much they disrupt movement, which is the
// lens this product cares about. A battle closes airspace; a protest rarely does.
var acledScores = map[string]int{
	"battles":                    85,
	"explosions/remote violence": 80,
	"violence against civilians": 70,
	"riots":                      45,
	"protests":                   25,
	"strategic developments":     20,
}

// ACLED collects armed conflict events.
//
// UNVERIFIED WIRE SHAPE. The service needs a registered key and email, and
// answers nothing at all unauthenticated, so the layout below is inferred
// rather than observed. As with the other unverified feeds the parser refuses
// an unrecognised shape rather than coping.
//
// Licence note: ACLED is free for non-commercial use and requires a separate
// licence otherwise. That is why this layer is registered but must not be
// enabled on a commercial deployment without checking the terms — the same
// class of constraint as GDELT, and the reason MinPlan alone is not sufficient
// protection here.
type ACLED struct {
	baseURL string
	key     string
	email   string
	client  *fetch.Client
}

func NewACLED(baseURL, key, email, userAgent string) *ACLED {
	if baseURL == "" {
		baseURL = DefaultACLEDBaseURL
	}
	return &ACLED{
		baseURL: baseURL,
		key:     strings.TrimSpace(key),
		email:   strings.TrimSpace(email),
		client:  fetch.New(acledTimeout, userAgent),
	}
}

func (a *ACLED) Configured() bool { return a.key != "" && a.email != "" }

func (a *ACLED) Descriptor() situation.Descriptor {
	return situation.Descriptor{
		LayerID:  acledLayerID,
		Label:    "Armed conflict events",
		Category: situation.CategoryConflict,
		Kind:     situation.KindMap,
		Geometry: situation.GeometryPoint,
		Provider: acledProvider,
		Product:  acledProduct,
		Interval: acledInterval,
		Timeout:  acledTimeout,
		TTL:      acledTTL,
		// A rolling window over a moving archive, not the current state of the
		// world: an event leaving the window happened, it was not retracted.
		Replace:     false,
		MinPlan:     domain.PlanBusiness,
		Available:   a.Configured(),
		Attribution: "ACLED — Armed Conflict Location & Event Data Project",
		Licence:     "acled-terms-of-use-non-commercial",
	}
}

func (a *ACLED) Collect(ctx context.Context, _ situation.State) (situation.Batch, error) {
	if !a.Configured() {
		return situation.Batch{}, situation.ErrUnavailable
	}
	now := time.Now().UTC()

	endpoint := a.baseURL + "?" + url.Values{
		"key":              {a.key},
		"email":            {a.email},
		"event_date":       {now.AddDate(0, 0, -acledWindowDays).Format("2006-01-02")},
		"event_date_where": {">="},
		"limit":            {"2000"},
	}.Encode()

	body, err := a.client.Get(ctx, endpoint, acledLimit)
	if err != nil {
		// The credential is a query parameter here, not a header — the service
		// offers no alternative — so it must never reach a log line.
		return situation.Batch{}, redactACLED(err, a.key)
	}

	observations, err := parseACLED(body, now)
	if err != nil {
		return situation.Batch{}, redactACLED(err, a.key)
	}

	return situation.Batch{
		LayerID:      acledLayerID,
		Observations: observations,
		State:        situation.State{FetchedAt: now},
		ObservedAt:   now,
	}, nil
}

// redactACLED strips the key from an error before it can be logged.
//
// The service takes its credential as a query parameter, and fetch errors carry
// the URL. Without this the key ends up in the scheduler's warning log and then
// in whatever aggregates it.
func redactACLED(err error, key string) error {
	if err == nil || key == "" {
		return err
	}
	message := strings.ReplaceAll(err.Error(), key, "REDACTED")
	message = strings.ReplaceAll(message, url.QueryEscape(key), "REDACTED")
	return fmt.Errorf("%s", message)
}

type providerACLED struct {
	Data []struct {
		EventIDCnty string `json:"event_id_cnty"`
		EventDate   string `json:"event_date"`
		EventType   string `json:"event_type"`
		SubEvent    string `json:"sub_event_type"`
		Country     string `json:"country"`
		Location    string `json:"location"`
		Latitude    string `json:"latitude"`
		Longitude   string `json:"longitude"`
		Fatalities  string `json:"fatalities"`
		Notes       string `json:"notes"`
		Source      string `json:"source"`
	} `json:"data"`
}

// parseACLED maps the response, refusing an unrecognised shape.
//
// Numeric fields arrive as strings in this API, which is why they are parsed
// rather than typed.
func parseACLED(body []byte, now time.Time) ([]situation.Observation, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil, fmt.Errorf("acled: empty response")
	}
	if !strings.HasPrefix(trimmed, "{") {
		return nil, fmt.Errorf("acled: response is not JSON: %s", firstLine(trimmed))
	}

	var payload providerACLED
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("acled: decode: %w", err)
	}
	if payload.Data == nil {
		return nil, fmt.Errorf(
			"acled: response has no data array, so this is not the shape this parser was written for")
	}

	observations := make([]situation.Observation, 0, len(payload.Data))
	for _, record := range payload.Data {
		identifier := strings.TrimSpace(record.EventIDCnty)
		if identifier == "" {
			continue
		}

		latitude, errLat := strconv.ParseFloat(strings.TrimSpace(record.Latitude), 64)
		longitude, errLon := strconv.ParseFloat(strings.TrimSpace(record.Longitude), 64)
		if errLat != nil || errLon != nil {
			continue
		}

		observedAt, err := time.Parse("2006-01-02", strings.TrimSpace(record.EventDate))
		if err != nil {
			continue
		}
		observedAt = observedAt.UTC()

		eventType := strings.ToLower(strings.TrimSpace(record.EventType))
		score, ok := acledScores[eventType]
		if !ok {
			score = 40
		}

		geometry, err := json.Marshal(map[string]any{
			"type": "Point", "coordinates": []float64{longitude, latitude},
		})
		if err != nil {
			continue
		}

		metrics := map[string]float64{}
		if fatalities, err := strconv.ParseFloat(strings.TrimSpace(record.Fatalities), 64); err == nil {
			metrics["fatalities"] = fatalities
		}

		attributes := map[string]string{"event_type": strings.TrimSpace(record.EventType)}
		for key, value := range map[string]string{
			"sub_event_type": record.SubEvent,
			"country":        record.Country,
			"location":       record.Location,
			"source":         record.Source,
		} {
			if trimmedValue := strings.TrimSpace(value); trimmedValue != "" {
				attributes[key] = trimmedValue
			}
		}

		observation := situation.Observation{
			LayerID:       acledLayerID,
			SourceID:      identifier,
			Fingerprint:   fingerprint(acledLayerID, identifier, record.Fatalities, record.Notes),
			Category:      situation.CategoryConflict,
			Severity:      severityForScoreValue(score),
			SeverityScore: score,
			Headline:      acledHeadline(record.EventType, record.Location, record.Country),
			Summary:       strings.TrimSpace(record.Notes),
			Link:          "https://acleddata.com/",
			Language:      "en",
			Geometry:      geometry,
			Metrics:       metrics,
			Attributes:    attributes,
			ObservedAt:    observedAt,
			ExpiresAt:     observedAt.Add(acledTTL),
			Provenance: domain.SourceProvenance{
				Provider:   acledProvider,
				Product:    acledProduct,
				ObservedAt: observedAt,
				IngestedAt: now,
			},
		}
		observation.BBox, _ = situation.BBoxOf(geometry)

		observations = append(observations, observation)
	}
	return observations, nil
}

func acledHeadline(eventType, location, country string) string {
	headline := strings.TrimSpace(eventType)
	if headline == "" {
		headline = "Conflict event"
	}
	where := strings.TrimSpace(location)
	if where == "" {
		where = strings.TrimSpace(country)
	} else if trimmedCountry := strings.TrimSpace(country); trimmedCountry != "" {
		where += ", " + trimmedCountry
	}
	if where == "" {
		return headline
	}
	return headline + " — " + where
}

// severityForScoreValue mirrors the shared banding. Named separately from the
// eonet helper so the two feeds do not silently share a threshold change.
func severityForScoreValue(score int) situation.Severity {
	return severityForScore(score)
}

var (
	_ situation.Collector    = (*ACLED)(nil)
	_ situation.Credentialed = (*ACLED)(nil)
)
