package situation

import (
	"encoding/json"
	"testing"
)

func TestBBoxOfPolygon(t *testing.T) {
	geometry := json.RawMessage(`{"type":"Polygon","coordinates":[[[-20.0,15.0],[-10.0,5.0],[-15.0,20.0],[-20.0,15.0]]]}`)

	box, ok := BBoxOf(geometry)
	if !ok {
		t.Fatal("BBoxOf reported no geometry")
	}
	want := BBox{MinLon: -20, MinLat: 5, MaxLon: -10, MaxLat: 20}
	if box != want {
		t.Errorf("box = %+v, want %+v", box, want)
	}
}

func TestBBoxOfPoint(t *testing.T) {
	geometry := json.RawMessage(`{"type":"Point","coordinates":[12.5,-4.25]}`)

	box, ok := BBoxOf(geometry)
	if !ok {
		t.Fatal("BBoxOf reported no geometry")
	}
	// A point is a degenerate box, not an absent one. Reporting it as absent
	// would drop every point layer out of viewport queries.
	want := BBox{MinLon: 12.5, MinLat: -4.25, MaxLon: 12.5, MaxLat: -4.25}
	if box != want {
		t.Errorf("box = %+v, want %+v", box, want)
	}
}

func TestBBoxOfMultiPolygonSpansAllPolygons(t *testing.T) {
	geometry := json.RawMessage(`{"type":"MultiPolygon","coordinates":[` +
		`[[[0.0,0.0],[1.0,0.0],[1.0,1.0],[0.0,0.0]]],` +
		`[[[10.0,10.0],[11.0,10.0],[11.0,11.0],[10.0,10.0]]]]}`)

	box, ok := BBoxOf(geometry)
	if !ok {
		t.Fatal("BBoxOf reported no geometry")
	}
	want := BBox{MinLon: 0, MinLat: 0, MaxLon: 11, MaxLat: 11}
	if box != want {
		t.Errorf("box = %+v, want %+v", box, want)
	}
}

func TestBBoxOfAntimeridianSpanClampsToWholeWorld(t *testing.T) {
	// A ring crossing 180 degrees arrives with longitudes at both extremes. A
	// naive min/max produces a box spanning the entire globe the wrong way
	// round, which under-selects on a viewport query and hides the hazard.
	// Over-selecting is the safe direction.
	geometry := json.RawMessage(`{"type":"Polygon","coordinates":[[[179.0,10.0],[-179.0,10.0],[-179.0,20.0],[179.0,10.0]]]}`)

	box, ok := BBoxOf(geometry)
	if !ok {
		t.Fatal("BBoxOf reported no geometry")
	}
	if box.MinLon != -180 || box.MaxLon != 180 {
		t.Errorf("longitude = [%v %v], want [-180 180]", box.MinLon, box.MaxLon)
	}
	if box.MinLat != 10 || box.MaxLat != 20 {
		t.Errorf("latitude = [%v %v], want [10 20]", box.MinLat, box.MaxLat)
	}
}

func TestBBoxOfNilGeometryReportsAbsent(t *testing.T) {
	if _, ok := BBoxOf(nil); ok {
		t.Error("BBoxOf(nil) reported a box")
	}
}
