package situation

import (
	"context"
	"errors"
	"testing"
	"time"
)

var errContext = errors.New("upstream is unreachable")

func samplePlaces() []Place {
	return []Place{
		{
			Ident: "LPPT", ICAO: "LPPT", IATA: "LIS", Name: "Humberto Delgado", Kind: "large_airport",
			Country: "PT", Municipality: "Lisbon", Latitude: 38.7813, Longitude: -9.13592,
		},
		{
			Ident: "KJFK", ICAO: "KJFK", IATA: "JFK", Name: "John F Kennedy International", Kind: "large_airport",
			Country: "US", Municipality: "New York", Latitude: 40.6394, Longitude: -73.7793,
		},
		{
			Ident: "IATAONLY", ICAO: "", IATA: "XYZ", Name: "Codeshare Field", Kind: "small_airport",
			Country: "BR", Latitude: -3.1, Longitude: -60.0,
		},
	}
}

func TestMemoryStorePlaceContract(t *testing.T) {
	assertPlaceContract(t, NewMemoryStore())
}

// assertPlaceContract holds every store to the same lookup behaviour, so the
// memory store used in unit tests cannot drift from the one in production.
func assertPlaceContract(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()

	written, err := store.ReplacePlaces(ctx, samplePlaces())
	if err != nil {
		t.Fatalf("ReplacePlaces: %v", err)
	}
	if written != 3 {
		t.Errorf("wrote %d places, want 3", written)
	}

	byICAO, ok, err := store.LookupPlace(ctx, "LPPT")
	if err != nil || !ok {
		t.Fatalf("LookupPlace by ICAO: ok=%v err=%v", ok, err)
	}
	if byICAO.Latitude != 38.7813 || byICAO.IATA != "LIS" {
		t.Errorf("LPPT = %+v", byICAO)
	}

	// Both code systems are in daily use and a caller has whichever one it was
	// given, so either must resolve.
	byIATA, ok, err := store.LookupPlace(ctx, "JFK")
	if err != nil || !ok {
		t.Fatalf("LookupPlace by IATA: ok=%v err=%v", ok, err)
	}
	if byIATA.ICAO != "KJFK" {
		t.Errorf("JFK resolved to %+v", byIATA)
	}

	// Codes are written upper case everywhere but arrive from URLs in whatever
	// case someone typed.
	lower, ok, err := store.LookupPlace(ctx, "lppt")
	if err != nil || !ok {
		t.Fatalf("lower-case lookup: ok=%v err=%v", ok, err)
	}
	if lower.Ident != "LPPT" {
		t.Errorf("lower-case lookup resolved to %+v", lower)
	}

	// An aerodrome with only an IATA code still resolves by it.
	if _, ok, err := store.LookupPlace(ctx, "XYZ"); err != nil || !ok {
		t.Errorf("IATA-only lookup: ok=%v err=%v", ok, err)
	}

	// Absent is reported, not faked. A zero-valued Place would put the
	// aerodrome at the origin, in the Gulf of Guinea, which looks like data.
	place, ok, err := store.LookupPlace(ctx, "ZZZZ")
	if err != nil {
		t.Fatalf("unknown lookup: %v", err)
	}
	if ok {
		t.Errorf("an unknown code resolved to %+v", place)
	}

	// An empty code must not match the many rows with an empty ICAO.
	if _, ok, err := store.LookupPlace(ctx, ""); err != nil || ok {
		t.Errorf("an empty code resolved: ok=%v err=%v", ok, err)
	}
}

func TestReplacePlacesIsWholesale(t *testing.T) {
	assertReplaceIsWholesale(t, NewMemoryStore())
}

func assertReplaceIsWholesale(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()

	if _, err := store.ReplacePlaces(ctx, samplePlaces()); err != nil {
		t.Fatalf("first ReplacePlaces: %v", err)
	}

	// An aerodrome that closes should leave the table, so the refresh is a
	// replace rather than a merge.
	if _, err := store.ReplacePlaces(ctx, []Place{{
		Ident: "LPPT", ICAO: "LPPT", IATA: "LIS", Name: "Humberto Delgado",
		Latitude: 38.7813, Longitude: -9.13592,
	}}); err != nil {
		t.Fatalf("second ReplacePlaces: %v", err)
	}

	if _, ok, _ := store.LookupPlace(ctx, "KJFK"); ok {
		t.Error("a place absent from the replacement set survived")
	}
	if _, ok, _ := store.LookupPlace(ctx, "LPPT"); !ok {
		t.Error("a place present in the replacement set was lost")
	}
}

// scriptedLoader stands in for the reference file.
type scriptedLoader struct {
	calls  int
	places []Place
	state  State
	err    error
	seen   []State
}

func (s *scriptedLoader) LayerID() string         { return "places.test" }
func (s *scriptedLoader) Interval() time.Duration { return 24 * time.Hour }

func (s *scriptedLoader) Load(_ context.Context, prev State) ([]Place, State, error) {
	s.calls++
	s.seen = append(s.seen, prev)
	if s.err != nil {
		return nil, State{}, s.err
	}
	return s.places, s.state, nil
}

func TestSchedulerLoadsReferencePlaces(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	loader := &scriptedLoader{places: samplePlaces(), state: State{ETag: `W/"v1"`}}

	store := NewMemoryStore()
	scheduler := NewScheduler(NewRegistry(), store)
	scheduler.now = func() time.Time { return now }
	scheduler.Places = loader

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if loader.calls != 1 {
		t.Fatalf("loaded %d times, want 1", loader.calls)
	}
	if _, ok, _ := store.LookupPlace(context.Background(), "LPPT"); !ok {
		t.Error("the reference set was not stored")
	}
}

func TestSchedulerLoadsPlacesOnItsOwnCadence(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	loader := &scriptedLoader{places: samplePlaces()}

	scheduler := NewScheduler(NewRegistry(), NewMemoryStore())
	scheduler.now = func() time.Time { return now }
	scheduler.Places = loader

	for _, offset := range []time.Duration{0, time.Hour, 2 * time.Hour} {
		scheduler.now = func() time.Time { return now.Add(offset) }
		if err := scheduler.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce at %s: %v", offset, err)
		}
	}
	// A daily file polled every fifteen seconds would be five and a half
	// thousand pointless requests a day, each for twelve megabytes if the host
	// ever stopped honouring conditional requests.
	if loader.calls != 1 {
		t.Errorf("loaded %d times within a day, want 1", loader.calls)
	}

	scheduler.now = func() time.Time { return now.Add(25 * time.Hour) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce after a day: %v", err)
	}
	if loader.calls != 2 {
		t.Errorf("loaded %d times after a day elapsed, want 2", loader.calls)
	}
}

func TestSchedulerFeedsStoredValidatorsBackToTheLoader(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	loader := &scriptedLoader{places: samplePlaces(), state: State{ETag: `W/"v1"`}}

	scheduler := NewScheduler(NewRegistry(), NewMemoryStore())
	scheduler.now = func() time.Time { return now }
	scheduler.Places = loader

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}
	scheduler.now = func() time.Time { return now.Add(25 * time.Hour) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}

	// This is where conditional requests pay off most: the file is twelve
	// megabytes and the host answers 304 when nothing changed.
	if len(loader.seen) != 2 {
		t.Fatalf("loaded %d times", len(loader.seen))
	}
	if loader.seen[1].ETag != `W/"v1"` {
		t.Errorf("second load was handed ETag %q, want the stored one", loader.seen[1].ETag)
	}
}

func TestSchedulerKeepsThePreviousPlacesWhenTheLoadFails(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	loader := &scriptedLoader{places: samplePlaces()}

	store := NewMemoryStore()
	scheduler := NewScheduler(NewRegistry(), store)
	scheduler.now = func() time.Time { return now }
	scheduler.Places = loader

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}

	loader.err = errContext
	scheduler.now = func() time.Time { return now.Add(25 * time.Hour) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}

	// A failed refresh must leave the last good set in place. Wiping it would
	// break every code lookup until the next successful download, a day later.
	if _, ok, _ := store.LookupPlace(context.Background(), "LPPT"); !ok {
		t.Error("a failed refresh cleared the reference table")
	}
}

func TestSchedulerRunsWithoutAPlaceLoader(t *testing.T) {
	// Reference data is optional; nothing else depends on it being wired.
	scheduler := NewScheduler(NewRegistry(scripted("gdacs", time.Minute)), NewMemoryStore())
	scheduler.now = func() time.Time { return time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC) }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
}

// unconfiguredCollector reports itself as needing a credential nobody supplied.
type unconfiguredCollector struct {
	descriptor Descriptor
	calls      int
}

func (u *unconfiguredCollector) Descriptor() Descriptor { return u.descriptor }

func (u *unconfiguredCollector) Collect(context.Context, State) (Batch, error) {
	u.calls++
	return Batch{}, ErrUnavailable
}

func TestSchedulerNeverAccruesFailuresForAnUnconfiguredLayer(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	// Available false is how a credentialed feed reports a missing key.
	unconfigured := &unconfiguredCollector{descriptor: Descriptor{
		LayerID: "notam.faa", Label: "NOTAMs",
		Category: CategoryHazard, Kind: KindMap, Geometry: GeometryPoint,
		Provider: "test", Interval: time.Minute, TTL: time.Hour,
		Available: false, Attribution: "FAA", Licence: "public-domain",
	}}

	store := NewMemoryStore()
	scheduler := NewScheduler(NewRegistry(unconfigured), store)
	scheduler.now = func() time.Time { return now }

	for cycle := range 5 {
		scheduler.now = func() time.Time { return now.Add(time.Duration(cycle*2) * time.Minute) }
		if err := scheduler.RunOnce(context.Background()); err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
	}

	// Not polled at all: a missing credential is a deployment choice, not an
	// outage, and retrying it would log an error every tick for something
	// nobody intends to fix.
	if unconfigured.calls != 0 {
		t.Errorf("an unconfigured layer was polled %d times", unconfigured.calls)
	}

	health, err := store.LoadHealth(context.Background(), "notam.faa")
	if err != nil {
		t.Fatalf("LoadHealth: %v", err)
	}
	// And crucially never marked as failing. A layer accruing failures would
	// back off exponentially and read, in the catalogue, as broken rather than
	// as switched off.
	if health.ConsecutiveFailures != 0 {
		t.Errorf("ConsecutiveFailures = %d, want 0", health.ConsecutiveFailures)
	}
	if health.LastError != "" {
		t.Errorf("LastError = %q, want empty", health.LastError)
	}
}

func TestSchedulerStopsPollingALayerThatReportsItselfUnavailable(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

	// Available true but Collect refuses: a credential that was configured
	// wrongly, or revoked after boot.
	latching := &unconfiguredCollector{descriptor: Descriptor{
		LayerID: "conflict.acled", Label: "ACLED",
		Category: CategoryConflict, Kind: KindMap, Geometry: GeometryPoint,
		Provider: "test", Interval: time.Minute, TTL: time.Hour,
		Available: true, Attribution: "ACLED", Licence: "acled-terms",
	}}

	store := NewMemoryStore()
	scheduler := NewScheduler(NewRegistry(latching), store)

	for cycle := range 4 {
		scheduler.now = func() time.Time { return now.Add(time.Duration(cycle*2) * time.Minute) }
		if err := scheduler.RunOnce(context.Background()); err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
	}

	// Tried once, then latched off. Retrying a credential that will never
	// arrive on its own is noise in the log, not resilience.
	if latching.calls != 1 {
		t.Errorf("polled %d times, want 1 before latching off", latching.calls)
	}

	health, err := store.LoadHealth(context.Background(), "conflict.acled")
	if err != nil {
		t.Fatalf("LoadHealth: %v", err)
	}
	if health.ConsecutiveFailures != 0 {
		t.Errorf("ConsecutiveFailures = %d, want 0 for an unconfigured layer", health.ConsecutiveFailures)
	}
}
