package situation

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// Delta summarises what one Apply changed. It is what the scheduler publishes
// over SSE, so it carries the worst score in the batch rather than the last
// one written.
type Delta struct {
	LayerID          string
	Added            int
	Updated          int
	Removed          int
	MaxSeverityScore int
	Headline         string

	// AddedMaxScore and AddedHeadline describe the worst thing that newly
	// arrived, as distinct from the worst thing in the batch.
	//
	// Alerts are raised on arrivals only. A cyclone whose assessment is revised
	// every hour is one event, and alerting on each revision would have a
	// single storm interrupting someone all day.
	AddedMaxScore int
	AddedHeadline string
}

// Changed reports whether the batch moved anything, so an unchanged poll can
// be published as nothing at all.
func (d Delta) Changed() bool { return d.Added > 0 || d.Updated > 0 || d.Removed > 0 }

// note records one written observation against the delta's running maxima.
func (d *Delta) note(observation Observation, isNew bool) {
	if observation.SeverityScore > d.MaxSeverityScore {
		d.MaxSeverityScore = observation.SeverityScore
		d.Headline = observation.Headline
	}
	if isNew && observation.SeverityScore > d.AddedMaxScore {
		d.AddedMaxScore = observation.SeverityScore
		d.AddedHeadline = observation.Headline
	}
}

// LayerQuery narrows a layer read to a viewport and a point in time.
type LayerQuery struct {
	// BBox is the viewport. Nil means the whole world.
	BBox *BBox

	// Since drops observations older than this, for incremental refreshes.
	Since time.Time

	// Now is the clock used to exclude expired observations. Injected rather
	// than read from time.Now so tests are not time-dependent.
	Now time.Time

	Limit int
}

// SourceHealth is one layer's persisted poll state.
//
// It lives in the database rather than in the scheduler's memory for two
// reasons: a restarted or newly-elected scheduler resumes without
// re-downloading every feed, and a failing provider's backoff survives a
// deploy instead of resetting to full speed on every rollout.
type SourceHealth struct {
	LayerID string

	// State carries the conditional-GET validators. Losing these turns every
	// poll back into a full download.
	State State

	LastFetchedAt time.Time

	// LastSuccessAt is preserved across failures: it is what freshness reports,
	// and a failing poll does not change when the data was last good.
	LastSuccessAt time.Time

	LastError           string
	ConsecutiveFailures int
	ObservationCount    int
}

// Store persists observations. Implementations must scope replace-mode writes
// to the batch's own layer: the first feed to refresh would otherwise wipe
// every other layer on the map.
type Store interface {
	Apply(ctx context.Context, batch Batch, replace bool) (Delta, error)
	ListLayer(ctx context.Context, layerID string, query LayerQuery) ([]Observation, error)

	// LoadHealth returns zero state for a layer that has never been polled,
	// rather than an error: the scheduler treats "never fetched" and "fetched
	// long ago" identically, so a missing row must not need handling at every
	// call site.
	LoadHealth(ctx context.Context, layerID string) (SourceHealth, error)
	SaveHealth(ctx context.Context, health SourceHealth) error

	// ListNews returns a page of the news rail, newest first.
	ListNews(ctx context.Context, query NewsQuery) (NewsPage, error)

	// PlaceStore resolves aerodrome codes to positions.
	PlaceStore

	// Reap deletes observations whose validity has lapsed, and any observed
	// before observedBefore regardless of the validity they claim. A zero
	// observedBefore applies no retention ceiling.
	Reap(ctx context.Context, now time.Time, observedBefore time.Time) (int, error)
}

// MemoryStore is an in-process Store for unit tests and local runs.
//
// Production uses PostgresStore: the API runs multiple replicas, and an
// in-process store would give every pod a different world, so the layer a user
// sees would flip between requests.
type MemoryStore struct {
	mu sync.RWMutex

	health map[string]SourceHealth

	// places is indexed by both code systems, so a lookup is one map hit
	// whichever the caller was given.
	places map[string]Place

	// observations is keyed by layer, then by the provider's SourceID, which
	// is the same identity the Postgres unique constraint enforces.
	observations map[string]map[string]Observation
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		observations: make(map[string]map[string]Observation),
		health:       make(map[string]SourceHealth),
		places:       make(map[string]Place),
	}
}

func (m *MemoryStore) Apply(_ context.Context, batch Batch, replace bool) (Delta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	layer := m.observations[batch.LayerID]
	if layer == nil {
		layer = make(map[string]Observation, len(batch.Observations))
		m.observations[batch.LayerID] = layer
	}

	delta := Delta{LayerID: batch.LayerID}
	present := make(map[string]struct{}, len(batch.Observations))

	for _, observation := range batch.Observations {
		present[observation.SourceID] = struct{}{}

		isNew := false
		switch existing, ok := layer[observation.SourceID]; {
		case !ok:
			delta.Added++
			isNew = true
		case existing.Fingerprint != observation.Fingerprint:
			delta.Updated++
		default:
			// Unchanged. Skipping the write is the point of the fingerprint:
			// a five-minute no-op refresh must not rewrite every row or raise
			// a spurious delta.
			continue
		}

		layer[observation.SourceID] = observation
		delta.note(observation, isNew)
	}

	// A replace-mode feed publishes the whole current world, so an observation
	// absent from the batch has been withdrawn rather than merely gone quiet.
	// This deliberately touches only this layer's map.
	if replace {
		for sourceID := range layer {
			if _, ok := present[sourceID]; !ok {
				delete(layer, sourceID)
				delta.Removed++
			}
		}
	}

	return delta, nil
}

func (m *MemoryStore) ListLayer(_ context.Context, layerID string, query LayerQuery) ([]Observation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	now := query.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	matches := make([]Observation, 0, len(m.observations[layerID]))
	for _, observation := range m.observations[layerID] {
		if !observation.ExpiresAt.IsZero() && observation.ExpiresAt.Before(now) {
			continue
		}
		if !query.Since.IsZero() && observation.ObservedAt.Before(query.Since) {
			continue
		}
		if query.BBox != nil && !observation.BBox.Intersects(*query.BBox) {
			continue
		}
		matches = append(matches, observation)
	}

	// Worst first, then by identity so the order is stable across polls.
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].SeverityScore != matches[j].SeverityScore {
			return matches[i].SeverityScore > matches[j].SeverityScore
		}
		return matches[i].SourceID < matches[j].SourceID
	})

	if query.Limit > 0 && len(matches) > query.Limit {
		matches = matches[:query.Limit]
	}
	return matches, nil
}

func (m *MemoryStore) ListNews(_ context.Context, query NewsQuery) (NewsPage, error) {
	cursor, err := decodeCursor(query.Cursor)
	if err != nil {
		return NewsPage{}, err
	}

	now := query.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	limit := newsLimit(query.Limit)

	m.mu.RLock()
	matches := make([]Observation, 0, 64)
	for _, layer := range m.observations {
		for _, observation := range layer {
			if observation.Category != CategoryNews {
				continue
			}
			if !observation.ExpiresAt.IsZero() && observation.ExpiresAt.Before(now) {
				continue
			}
			if !matchesAny(query.Languages, observation.Language) {
				continue
			}
			if !matchesAny(query.Countries, observation.CountryISO2) {
				continue
			}
			if query.Cursor != "" && !beforeCursor(observation, cursor) {
				continue
			}
			matches = append(matches, observation)
		}
	}
	m.mu.RUnlock()

	sort.Slice(matches, func(i, j int) bool {
		if !matches[i].ObservedAt.Equal(matches[j].ObservedAt) {
			return matches[i].ObservedAt.After(matches[j].ObservedAt)
		}
		return matches[i].SourceID < matches[j].SourceID
	})

	page := NewsPage{}
	if len(matches) > limit {
		matches = matches[:limit]
		// Only offer a cursor when a full page came back: a short page is the
		// end of the feed, and handing out a cursor there makes a client fetch
		// an empty page to discover it.
		last := matches[len(matches)-1]
		page.NextCursor = encodeCursor(newsCursor{ObservedAt: last.ObservedAt, SourceID: last.SourceID})
	}
	page.Items = matches
	return page, nil
}

func (m *MemoryStore) LoadHealth(_ context.Context, layerID string) (SourceHealth, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	health, ok := m.health[layerID]
	if !ok {
		return SourceHealth{LayerID: layerID}, nil
	}
	return health, nil
}

func (m *MemoryStore) SaveHealth(_ context.Context, health SourceHealth) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.health[health.LayerID] = health
	return nil
}

func (m *MemoryStore) ReplacePlaces(_ context.Context, places []Place) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Wholesale: an aerodrome that closes should leave the table, which a
	// merge would never do.
	m.places = make(map[string]Place, len(places)*2)
	for _, place := range places {
		if code := strings.ToUpper(strings.TrimSpace(place.ICAO)); code != "" {
			m.places[code] = place
		}
		if code := strings.ToUpper(strings.TrimSpace(place.IATA)); code != "" {
			m.places[code] = place
		}
	}
	return len(places), nil
}

func (m *MemoryStore) LookupPlace(_ context.Context, code string) (Place, bool, error) {
	normalised := strings.ToUpper(strings.TrimSpace(code))
	// An empty code must not match the many rows whose ICAO or IATA is blank.
	if normalised == "" {
		return Place{}, false, nil
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	place, ok := m.places[normalised]
	return place, ok, nil
}

func (m *MemoryStore) Reap(_ context.Context, now time.Time, observedBefore time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	removed := 0
	for _, layer := range m.observations {
		for sourceID, observation := range layer {
			lapsed := !observation.ExpiresAt.IsZero() && observation.ExpiresAt.Before(now)
			tooOld := !observedBefore.IsZero() && observation.ObservedAt.Before(observedBefore)
			if lapsed || tooOld {
				delete(layer, sourceID)
				removed++
			}
		}
	}
	return removed, nil
}

var _ Store = (*MemoryStore)(nil)
