package feeds

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/fetch"
)

const (
	reliefWebLayerID  = "news.reliefweb"
	reliefWebProvider = "api.reliefweb.int"
	reliefWebProduct  = "disasters-v2"

	reliefWebTTL      = 30 * 24 * time.Hour
	reliefWebInterval = 30 * time.Minute
	reliefWebTimeout  = 30 * time.Second
	reliefWebLimit    = 8 << 20
)

// DefaultReliefWebURL is the disasters endpoint.
const DefaultReliefWebURL = "https://api.reliefweb.int/v2/disasters"

// ReliefWeb collects ongoing humanitarian disasters from UN OCHA.
//
// UNVERIFIED WIRE SHAPE. The service requires an appname it will only issue on
// request — every plausible value is rejected with 403 — so the layout below is
// inferred rather than observed.
//
// As with the other unverified feeds, the parser refuses anything it does not
// recognise instead of coping. A refusal is a failing layer an operator can
// see; a lenient guess is confident nonsense on a map.
type ReliefWeb struct {
	baseURL string
	appName string
	client  *fetch.Client
}

func NewReliefWeb(baseURL, appName, userAgent string) *ReliefWeb {
	if baseURL == "" {
		baseURL = DefaultReliefWebURL
	}
	return &ReliefWeb{
		baseURL: baseURL,
		appName: strings.TrimSpace(appName),
		client:  fetch.New(reliefWebTimeout, userAgent),
	}
}

func (r *ReliefWeb) Configured() bool { return r.appName != "" }

func (r *ReliefWeb) Descriptor() situation.Descriptor {
	return situation.Descriptor{
		LayerID:  reliefWebLayerID,
		Label:    "Humanitarian disasters",
		Category: situation.CategoryHazard,
		Kind:     situation.KindMap,
		Geometry: situation.GeometryPoint,
		Provider: reliefWebProvider,
		Product:  reliefWebProduct,
		Interval: reliefWebInterval,
		Timeout:  reliefWebTimeout,
		TTL:      reliefWebTTL,
		// The query asks for currently-alert and ongoing disasters, so the
		// result is the present picture and one leaving it has ended.
		Replace:     true,
		MinPlan:     domain.PlanPro,
		Available:   r.Configured(),
		Attribution: "ReliefWeb — UN OCHA",
		Licence:     "CC-BY-3.0-IGO",
	}
}

func (r *ReliefWeb) Collect(ctx context.Context, _ situation.State) (situation.Batch, error) {
	if !r.Configured() {
		return situation.Batch{}, situation.ErrUnavailable
	}
	now := time.Now().UTC()

	endpoint := r.baseURL + "?" + url.Values{
		"appname": {r.appName},
		"profile": {"list"},
		"limit":   {"200"},
		// Current situations only. The archive runs to decades.
		"filter[field]":     {"status"},
		"filter[value][]":   {"ongoing"},
		"fields[include][]": {"name", "date.created", "primary_country.location", "primary_country.iso3", "url", "type.name", "status"},
	}.Encode()

	body, err := r.client.Get(ctx, endpoint, reliefWebLimit)
	if err != nil {
		return situation.Batch{}, err
	}

	observations, err := parseReliefWeb(body, now)
	if err != nil {
		return situation.Batch{}, err
	}

	return situation.Batch{
		LayerID:      reliefWebLayerID,
		Observations: observations,
		State:        situation.State{FetchedAt: now},
		ObservedAt:   now,
	}, nil
}

type providerReliefWeb struct {
	Data []struct {
		ID     json.Number `json:"id"`
		Fields struct {
			Name string `json:"name"`
			URL  string `json:"url"`
			Date struct {
				Created string `json:"created"`
			} `json:"date"`
			Status         string `json:"status"`
			PrimaryCountry struct {
				ISO3     string `json:"iso3"`
				Location struct {
					Lat float64 `json:"lat"`
					Lon float64 `json:"lon"`
				} `json:"location"`
			} `json:"primary_country"`
			Type []struct {
				Name string `json:"name"`
			} `json:"type"`
		} `json:"fields"`
	} `json:"data"`
}

// parseReliefWeb maps the response, refusing an unrecognised shape.
func parseReliefWeb(body []byte, now time.Time) ([]situation.Observation, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil, fmt.Errorf("reliefweb: empty response")
	}
	if !strings.HasPrefix(trimmed, "{") {
		return nil, fmt.Errorf("reliefweb: response is not JSON: %s", firstLine(trimmed))
	}

	var payload providerReliefWeb
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("reliefweb: decode: %w", err)
	}
	if payload.Data == nil {
		return nil, fmt.Errorf(
			"reliefweb: response has no data array, so this is not the shape this parser was written for")
	}

	observations := make([]situation.Observation, 0, len(payload.Data))
	for _, record := range payload.Data {
		identifier := strings.TrimSpace(record.ID.String())
		name := strings.TrimSpace(record.Fields.Name)
		if identifier == "" || name == "" {
			continue
		}

		observedAt, err := time.Parse(time.RFC3339, strings.TrimSpace(record.Fields.Date.Created))
		if err != nil {
			continue
		}
		observedAt = observedAt.UTC()

		latitude := record.Fields.PrimaryCountry.Location.Lat
		longitude := record.Fields.PrimaryCountry.Location.Lon
		if latitude == 0 && longitude == 0 {
			// A disaster with no location cannot be drawn, and the origin is
			// in the Gulf of Guinea.
			continue
		}

		geometry, err := json.Marshal(map[string]any{
			"type": "Point", "coordinates": []float64{longitude, latitude},
		})
		if err != nil {
			continue
		}

		attributes := map[string]string{"status": strings.TrimSpace(record.Fields.Status)}
		if iso3 := strings.TrimSpace(record.Fields.PrimaryCountry.ISO3); iso3 != "" {
			attributes["country_iso3"] = iso3
		}
		if len(record.Fields.Type) > 0 {
			attributes["event_type"] = strings.TrimSpace(record.Fields.Type[0].Name)
		}

		observation := situation.Observation{
			LayerID:  reliefWebLayerID,
			SourceID: identifier,
			// Status is part of the identity: a disaster's classification is
			// revised as it develops.
			Fingerprint:   fingerprint(reliefWebLayerID, identifier, name, record.Fields.Status),
			Category:      situation.CategoryHazard,
			Severity:      situation.SeverityWatch,
			SeverityScore: 55,
			Headline:      name,
			Link:          strings.TrimSpace(record.Fields.URL),
			Language:      "en",
			Geometry:      geometry,
			Attributes:    attributes,
			ObservedAt:    observedAt,
			ExpiresAt:     observedAt.Add(reliefWebTTL),
			Provenance: domain.SourceProvenance{
				Provider:   reliefWebProvider,
				Product:    reliefWebProduct,
				ObservedAt: observedAt,
				IngestedAt: now,
			},
		}
		observation.BBox, _ = situation.BBoxOf(geometry)

		observations = append(observations, observation)
	}
	return observations, nil
}

var (
	_ situation.Collector    = (*ReliefWeb)(nil)
	_ situation.Credentialed = (*ReliefWeb)(nil)
)
