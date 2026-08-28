package situation

import (
	"context"
	"errors"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

var (
	// ErrUnavailable means the source has no credential configured. It is not
	// a failure: the layer reports itself unavailable and the scheduler leaves
	// it alone rather than retrying and backing off forever.
	ErrUnavailable = errors.New("situation source is not configured")

	// ErrNotModified means the upstream answered 304, or returned a body
	// identical to the last one. Nothing needs parsing or writing.
	ErrNotModified = errors.New("situation source is unchanged")
)

// Kind decides which surface a layer feeds: the map, the news rail, or the
// indicator strip.
type Kind string

const (
	KindMap       Kind = "map"
	KindNews      Kind = "news"
	KindIndicator Kind = "indicator"
)

// GeometryKind is what a layer's observations carry, so the client can pick a
// render spec before any data has arrived.
type GeometryKind string

const (
	GeometryNone    GeometryKind = "none"
	GeometryPoint   GeometryKind = "point"
	GeometryPolygon GeometryKind = "polygon"
)

// Descriptor is everything about a layer that is true before it is polled.
//
// The catalog endpoint is built from these, so the client never hardcodes a
// layer list and a layer added server-side appears without a client release.
type Descriptor struct {
	LayerID  string
	Label    string
	Category Category
	Kind     Kind
	Geometry GeometryKind

	Provider string
	Product  string

	Interval time.Duration
	Timeout  time.Duration

	// TTL bounds an observation whose feed gives no validity window, so the
	// reaper can still retire it.
	TTL time.Duration

	// Replace marks a feed that publishes the whole current world on every
	// poll, so observations absent from a batch are no longer true and must be
	// deleted rather than left to expire.
	Replace bool

	MinPlan domain.Plan

	// Available is false when a required credential is missing.
	Available bool

	// Attribution and Licence are required. Several sources permit reuse only
	// with credit, and two forbid commercial use outright, so these travel with
	// the layer to the client rather than living in a comment.
	Attribution string
	Licence     string
}

// State is what a collector remembers between polls, so an unchanged upstream
// costs one conditional request and no parsing.
type State struct {
	ETag         string
	LastModified string
	ContentHash  string
	Cursor       string
	FetchedAt    time.Time
}

// Batch is one poll's worth of observations plus the state to carry forward.
type Batch struct {
	LayerID      string
	Observations []Observation
	State        State
	ObservedAt   time.Time
}

// Serialized marks a collector whose provider will not tolerate concurrent or
// closely-spaced requests.
//
// Collectors sharing a lane are run one at a time with at least MinInterval
// between them. GDELT is the reason this exists: its limit is per service
// rather than per query, and exceeding it does not degrade gracefully — the
// response becomes a plain-text scolding and sustained pressure turns into
// connection resets.
type Serialized interface {
	Lane() string
	MinInterval() time.Duration
}

// Credentialed marks a collector that needs a credential this deployment may
// not have. Reported separately from failure: a missing key is a deployment
// choice, and the catalogue says "not configured" rather than offering an
// upgrade that would not help.
type Credentialed interface {
	Configured() bool
}

// Collector polls one upstream feed and normalises it into Observations.
//
// The shared contract is scheduling and persistence, deliberately not the wire
// format: implementations decode JSON, GeoJSON, RSS or CSV privately. A
// lowest-common-denominator wire type across seventeen unrelated providers
// would describe none of them well.
type Collector interface {
	Descriptor() Descriptor
	Collect(ctx context.Context, prev State) (Batch, error)
}
