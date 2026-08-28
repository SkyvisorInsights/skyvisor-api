package situation

import (
	"context"
	"time"
)

// Place is one aerodrome, reduced to what a code lookup needs.
//
// Deliberately not an Observation: it describes somewhere that exists rather
// than something that happened, has no validity window and never expires.
type Place struct {
	Ident        string
	ICAO         string
	IATA         string
	Name         string
	Kind         string
	Country      string
	Municipality string
	Latitude     float64
	Longitude    float64
}

// PlaceLoader fetches aerodrome reference data.
//
// Separate from Collector because it produces reference rows rather than
// observations. Forcing it into that interface would mean a collector that
// returns an empty batch and writes somewhere else as a side effect.
type PlaceLoader interface {
	LayerID() string
	Interval() time.Duration
	Load(ctx context.Context, prev State) ([]Place, State, error)
}

// PlaceStore resolves an aerodrome code to a position.
type PlaceStore interface {
	// ReplacePlaces swaps the whole reference set atomically. Callers must not
	// pass a short list: the loader is responsible for refusing a truncated
	// download, because a wholesale replace cannot tell one from a small update.
	ReplacePlaces(ctx context.Context, places []Place) (int, error)

	// LookupPlace finds an aerodrome by ICAO or IATA code. Reports false when
	// nothing matches, rather than a zero-valued Place at the origin.
	LookupPlace(ctx context.Context, code string) (Place, bool, error)
}
