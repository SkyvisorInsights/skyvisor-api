package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

var (
	// ErrUnknownSituationLayer means the layer is not registered at all.
	ErrUnknownSituationLayer = errors.New("unknown situation layer")

	// ErrSituationLayerRequiresUpgrade means the layer exists but the caller's
	// plan does not unlock it.
	ErrSituationLayerRequiresUpgrade = errors.New("situation layer requires a higher plan")
)

// defaultLayerLimit bounds a single layer read.
//
// It exists because the shared apiclient decodes through a 1 MiB limit, and a
// layer large enough to exceed it fails as a JSON decode error rather than an
// HTTP error, which is a confusing thing to debug.
const defaultLayerLimit = 2000

// Situation reads the global situation picture.
//
// Every entitlement decision lives here rather than in a handler or a template,
// so it cannot be walked around by calling the API directly.
type Situation struct {
	registry *situation.Registry
	store    situation.Store

	// Sampler answers point lookups. Nil disables them, which is a supported
	// configuration rather than an error.
	Sampler PointSampler

	// points caches point lookups. Fixed capacity on purpose: keys are
	// arbitrary coordinates, so cardinality is unbounded by construction.
	points *situation.PointCache

	now func() time.Time
}

func NewSituation(registry *situation.Registry, store situation.Store) *Situation {
	return &Situation{
		registry: registry,
		store:    store,
		points:   situation.NewPointCache(pointCacheEntries, pointCacheTTL),
		now:      func() time.Time { return time.Now().UTC() },
	}
}

// Catalog lists every layer with the caller's entitlement and each layer's
// current row count.
//
// Gated layers stay listed so the client can offer an upgrade instead of
// hiding a capability the account could buy.
func (s *Situation) Catalog(ctx context.Context, plan domain.Plan) ([]domain.SituationLayer, error) {
	now := s.now()
	entries := s.registry.Catalog(plan)

	layers := make([]domain.SituationLayer, 0, len(entries))
	for _, entry := range entries {
		layer := domain.SituationLayer{
			ID:              entry.LayerID,
			Label:           entry.Label,
			Category:        string(entry.Category),
			Kind:            string(entry.Kind),
			Geometry:        string(entry.Geometry),
			Provider:        entry.Provider,
			MinPlan:         entry.MinPlan,
			Entitled:        entry.Entitled,
			Available:       entry.Available,
			IntervalSeconds: int(entry.Interval.Seconds()),
			Attribution:     entry.Attribution,
			Licence:         entry.Licence,
		}

		// Counting an unentitled layer would leak how busy a layer the caller
		// cannot read is, and costs a query for a number they cannot act on.
		if entry.Entitled && entry.Available {
			observations, err := s.store.ListLayer(ctx, entry.LayerID, situation.LayerQuery{Now: now})
			if err != nil {
				return nil, fmt.Errorf("count layer %s: %w", entry.LayerID, err)
			}
			layer.Count = len(observations)

			health, err := s.store.LoadHealth(ctx, entry.LayerID)
			if err != nil {
				return nil, fmt.Errorf("read health for %s: %w", entry.LayerID, err)
			}
			layer.Freshness = freshnessOf(health, entry.Interval, now)
		}

		layers = append(layers, layer)
	}
	return layers, nil
}

// LayerGeoJSON renders one layer as a bare GeoJSON FeatureCollection.
//
// Bare rather than wrapped, because MapLibre consumes a FeatureCollection URL
// directly with no client-side adaptation. Everything a wrapper would carry —
// label, attribution, freshness — is already on the catalog.
func (s *Situation) LayerGeoJSON(ctx context.Context, plan domain.Plan, layerID string, query situation.LayerQuery) ([]byte, error) {
	descriptor, ok := s.registry.Descriptor(layerID)
	if !ok {
		return nil, ErrUnknownSituationLayer
	}
	if !s.registry.Entitled(layerID, plan) {
		return nil, ErrSituationLayerRequiresUpgrade
	}

	observations, err := s.store.ListLayer(ctx, layerID, s.clampQuery(plan, query))
	if err != nil {
		return nil, fmt.Errorf("read layer %s: %w", layerID, err)
	}

	// Non-nil so an empty layer serialises as [] rather than null. MapLibre
	// treats a null features array as a parse error and drops the source
	// without reporting anything.
	features := make([]geoJSONFeature, 0, len(observations))
	for _, observation := range observations {
		if len(observation.Geometry) == 0 {
			continue
		}
		features = append(features, geoJSONFeature{
			Type:       "Feature",
			Geometry:   observation.Geometry,
			Properties: propertiesOf(observation, descriptor),
		})
	}

	return json.Marshal(geoJSONCollection{Type: "FeatureCollection", Features: features})
}

// News returns a page of the situation news rail.
//
// Not gated by plan, and that is a licence constraint rather than a product
// decision: the rail is fed by GDELT, which is CC-BY-NC-SA 4.0 and forbids
// commercial use. Putting it behind a paid tier would be selling it. The
// history clamp does not apply either, for the same reason.
func (s *Situation) News(ctx context.Context, _ domain.Plan, query situation.NewsQuery) (domain.SituationNewsPage, error) {
	query.Now = s.now()

	page, err := s.store.ListNews(ctx, query)
	if err != nil {
		// A bad cursor is the caller's mistake and travels as a 422; anything
		// else is ours.
		if errors.Is(err, situation.ErrInvalidCursor) {
			return domain.SituationNewsPage{}, err
		}
		return domain.SituationNewsPage{}, fmt.Errorf("read news: %w", err)
	}

	events := make([]domain.SituationEvent, 0, len(page.Items))
	for _, observation := range page.Items {
		event := domain.SituationEvent{
			ID:         observation.SourceID,
			Layer:      observation.LayerID,
			Category:   string(observation.Category),
			Severity:   string(observation.Severity),
			Score:      observation.SeverityScore,
			Headline:   observation.Headline,
			Summary:    observation.Summary,
			Link:       observation.Link,
			Language:   observation.Language,
			Country:    observation.CountryISO2,
			Attributes: observation.Attributes,
			ObservedAt: observation.ObservedAt.UTC(),
		}
		// Per item rather than once per page: the licence requires credit
		// wherever the content appears, and a client may render one card in
		// isolation.
		if descriptor, ok := s.registry.Descriptor(observation.LayerID); ok {
			event.Attribution = descriptor.Attribution
		}
		events = append(events, event)
	}

	return domain.SituationNewsPage{Data: events, NextCursor: page.NextCursor}, nil
}

type geoJSONCollection struct {
	Type     string           `json:"type"`
	Features []geoJSONFeature `json:"features"`
}

type geoJSONFeature struct {
	Type       string          `json:"type"`
	Geometry   json.RawMessage `json:"geometry"`
	Properties map[string]any  `json:"properties"`
}

// propertiesOf carries only what the map needs to draw and label a feature.
//
// Summary is deliberately excluded: a SIGMET's raw bulletin runs to several
// hundred bytes and multiplying that across every feature is what pushes a
// layer past the client's decode limit. It is fetched on click instead.
func propertiesOf(observation situation.Observation, descriptor situation.Descriptor) map[string]any {
	properties := map[string]any{
		"layer":       observation.LayerID,
		"source_id":   observation.SourceID,
		"category":    string(observation.Category),
		"severity":    string(observation.Severity),
		"score":       observation.SeverityScore,
		"headline":    observation.Headline,
		"observed_at": observation.ObservedAt.UTC().Format(time.RFC3339),
		"provider":    descriptor.Provider,
	}
	if observation.Link != "" {
		properties["link"] = observation.Link
	}
	if !observation.ValidTo.IsZero() {
		properties["valid_to"] = observation.ValidTo.UTC().Format(time.RFC3339)
	}
	for key, value := range observation.Attributes {
		properties[key] = value
	}
	return properties
}

// clampQuery narrows a request to what the plan allows.
//
// A caller asking for more history than their plan permits gets the plan's
// window rather than an error: the request is reasonable, the answer is just
// narrower. A narrower request than the plan allows is honoured as asked.
func (s *Situation) clampQuery(plan domain.Plan, query situation.LayerQuery) situation.LayerQuery {
	now := s.now()
	query.Now = now

	earliest := now.Add(-situation.HistoryWindow(plan))
	if query.Since.IsZero() || query.Since.Before(earliest) {
		query.Since = earliest
	}
	if query.Limit <= 0 || query.Limit > defaultLayerLimit {
		query.Limit = defaultLayerLimit
	}
	return query
}

// freshnessOf reports how current a layer is, from its last successful poll.
//
// Deliberately measured on the poll rather than on the newest observation. A
// layer whose upstream has been failing for an hour still holds observations
// that are valid for hours yet; reading the observations would call that fresh
// and hide exactly the problem an operator needs to see.
//
// A layer is stale once it has missed two of its own poll intervals.
func freshnessOf(health situation.SourceHealth, interval time.Duration, now time.Time) *domain.DataFreshness {
	staleAfter := int((2 * interval).Seconds())

	// Never successfully polled. Claiming any freshness here would be a lie,
	// including calling it stale.
	if health.LastSuccessAt.IsZero() {
		return &domain.DataFreshness{Status: "unknown", StaleAfter: staleAfter}
	}

	age := now.Sub(health.LastSuccessAt)
	if age < 0 {
		age = 0
	}

	freshness := &domain.DataFreshness{
		Status:     "fresh",
		ObservedAt: health.LastSuccessAt.UTC(),
		AgeSeconds: int(age.Seconds()),
		StaleAfter: staleAfter,
	}
	if age > 2*interval {
		freshness.Status = "stale"
	}
	return freshness
}
