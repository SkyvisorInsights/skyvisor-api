package situation

import "encoding/json"

// antimeridianSpanDegrees is the longitude span past which a geometry is
// assumed to cross 180 degrees rather than genuinely wrap most of the globe.
const antimeridianSpanDegrees = 180

// BBoxOf derives the bounding box of a GeoJSON geometry object.
//
// It reports false when there is no geometry to bound. A point yields a
// degenerate box rather than an absent one, because reporting it as absent
// would drop every point layer out of viewport queries.
//
// The coordinate array is walked generically instead of being decoded per
// geometry type: Point, LineString, Polygon and their Multi variants differ
// only in nesting depth, and the box is the same question at every depth.
func BBoxOf(geometry json.RawMessage) (BBox, bool) {
	if len(geometry) == 0 {
		return BBox{}, false
	}

	var decoded struct {
		Coordinates any `json:"coordinates"`
	}
	if err := json.Unmarshal(geometry, &decoded); err != nil {
		return BBox{}, false
	}

	box := BBox{MinLon: 180, MinLat: 90, MaxLon: -180, MaxLat: -90}
	found := false
	walkPositions(decoded.Coordinates, func(lon, lat float64) {
		found = true
		box.MinLon = min(box.MinLon, lon)
		box.MaxLon = max(box.MaxLon, lon)
		box.MinLat = min(box.MinLat, lat)
		box.MaxLat = max(box.MaxLat, lat)
	})
	if !found {
		return BBox{}, false
	}

	// A geometry crossing the antimeridian arrives with longitudes at both
	// extremes, and a naive min/max then describes the long way round the
	// globe. Clamping over-selects on a viewport query; the alternative
	// under-selects and hides the hazard entirely.
	if box.MaxLon-box.MinLon > antimeridianSpanDegrees {
		box.MinLon, box.MaxLon = -180, 180
	}
	return box, true
}

// walkPositions visits every [longitude, latitude] pair in a decoded GeoJSON
// coordinate array, at whatever nesting depth it appears.
func walkPositions(node any, visit func(lon, lat float64)) {
	values, ok := node.([]any)
	if !ok || len(values) == 0 {
		return
	}

	if lon, lat, isPosition := position(values); isPosition {
		visit(lon, lat)
		return
	}
	for _, value := range values {
		walkPositions(value, visit)
	}
}

// position reports whether values is a coordinate pair rather than a nested
// array. GeoJSON positions may carry a third elevation element, which is
// ignored here.
func position(values []any) (lon, lat float64, ok bool) {
	if len(values) < 2 {
		return 0, 0, false
	}
	lon, ok = values[0].(float64)
	if !ok {
		return 0, 0, false
	}
	lat, ok = values[1].(float64)
	if !ok {
		return 0, 0, false
	}
	return lon, lat, true
}

// Intersects reports whether two boxes overlap, edges included.
//
// Boxes clamped for an antimeridian crossing span the whole world and so
// intersect everything, which over-selects rather than hiding a hazard.
func (b BBox) Intersects(other BBox) bool {
	return b.MinLon <= other.MaxLon &&
		b.MaxLon >= other.MinLon &&
		b.MinLat <= other.MaxLat &&
		b.MaxLat >= other.MinLat
}
