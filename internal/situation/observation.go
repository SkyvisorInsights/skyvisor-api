// Package situation models global situational-awareness data: hazards, seismic
// events, fires, conflicts, news and market indicators, normalised from many
// unrelated public feeds into one observation type.
//
// The shared abstraction here is the scheduling and persistence contract, not
// the wire format. Each collector in the feeds subpackage owns its own parsing
// and emits Observations; nothing in this package knows what JSON, XML or CSV a
// given provider speaks.
package situation

import (
	"encoding/json"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// Category groups layers for the client's rails and filters.
type Category string

const (
	CategoryHazard   Category = "hazard"
	CategorySeismic  Category = "seismic"
	CategoryFire     Category = "fire"
	CategoryConflict Category = "conflict"
	CategoryNews     Category = "news"
	CategoryMarket   Category = "market"
	CategoryAir      Category = "air"
)

// Severity is the coarse band clients colour by. SeverityScore carries the
// orderable detail; this exists so a legend has a fixed, small vocabulary.
type Severity string

const (
	SeverityInfo     Severity = "info"
	SeverityAdvisory Severity = "advisory"
	SeverityWatch    Severity = "watch"
	SeverityWarning  Severity = "warning"
	SeveritySevere   Severity = "severe"
)

// BBox is the bounding box of an Observation's geometry, in degrees.
//
// It exists so the store can answer viewport queries with a btree index
// instead of PostGIS. Zero value means "no geometry"; callers must check
// Observation.Geometry rather than testing this for emptiness, because a
// degenerate point at the origin is a legitimate box.
type BBox struct {
	MinLon float64
	MinLat float64
	MaxLon float64
	MaxLat float64
}

// Observation is one thing that is true about the world, from one provider.
//
// The three time fields are deliberately distinct and must not be collapsed:
//
//   - ObservedAt is when the world was like this. It orders the news rail and
//     drives DataFreshness.
//   - ValidFrom/ValidTo is the forecast window, which decides whether a hazard
//     should be drawn at all. A SIGMET issued at 08:35 can be valid until 12:35
//     the next day; an earthquake has no validity window whatsoever.
//   - ExpiresAt is the storage lifetime the reaper deletes on.
//
// Collapsing ObservedAt and ValidFrom breaks SIGMETs; collapsing ValidTo and
// ExpiresAt breaks anything with no validity window.
type Observation struct {
	LayerID  string
	SourceID string // provider's stable identity within the layer

	// Fingerprint changes when the observation's content changes, so an
	// unchanged row can be skipped on upsert rather than rewritten.
	Fingerprint string

	Category      Category
	Severity      Severity
	SeverityScore int // 0..100; orders the rail and gates alerting

	Headline string
	Summary  string
	Link     string // the source's own URL, always populated where one exists

	Language    string // BCP-47
	CountryISO2 string

	// Geometry is a GeoJSON geometry object, not a Feature and not a
	// FeatureCollection. Nil when the observation has no location.
	Geometry json.RawMessage
	BBox     BBox

	Metrics    map[string]float64 // magnitude, top_ft, frp_mw, price_usd
	Attributes map[string]string  // hazard, qualifier, icao, fir, domain

	ValidFrom  time.Time
	ValidTo    time.Time
	ObservedAt time.Time
	ExpiresAt  time.Time

	Provenance domain.SourceProvenance
}
