package services

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/feeds"
)

// stubSampler stands in for the four upstreams, one switch per block.
type stubSampler struct {
	weather, marine, air feeds.PointReading
	metar, taf           feeds.StationReport

	weatherErr, marineErr, airErr error
	metarErr, tafErr              error

	delay time.Duration

	// Guarded: the blocks are fetched concurrently, and an unsynchronised map
	// here panics on concurrent write rather than reporting anything useful.
	mu    sync.Mutex
	calls map[string]int
}

func newStubSampler() *stubSampler {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	return &stubSampler{
		weather: feeds.PointReading{
			Values:     map[string]float64{"temperature_2m": 22.6, "wind_speed_10m": 3.3},
			Units:      map[string]string{"temperature_2m": "°C", "wind_speed_10m": "kn"},
			ObservedAt: now,
		},
		marine: feeds.PointReading{Values: map[string]float64{"wave_height": 2.02}, ObservedAt: now},
		air:    feeds.PointReading{Values: map[string]float64{"pm10": 17.6}, ObservedAt: now},
		metar: feeds.StationReport{
			ICAO: "LPPT", Name: "Lisboa", Latitude: 38.77, Longitude: -9.13,
			Raw: "METAR LPPT 281100Z VRB07KT", ObservedAt: now,
			Values:     map[string]float64{"temperature_c": 23},
			Attributes: map[string]string{"wind_direction": "VRB"},
		},
		taf: feeds.StationReport{
			ICAO: "LPPT", Raw: "TAF LPPT 281100Z",
			ValidFrom: now, ValidTo: now.Add(30 * time.Hour), ObservedAt: now,
		},
		calls: map[string]int{},
	}
}

func (s *stubSampler) record(ctx context.Context, name string) error {
	s.mu.Lock()
	s.calls[name]++
	s.mu.Unlock()

	if s.delay == 0 {
		return nil
	}
	// Honours cancellation, as a real HTTP client does: a stub that ignores the
	// context would make the budget test pass without the budget working.
	select {
	case <-time.After(s.delay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *stubSampler) Weather(ctx context.Context, _, _ float64) (feeds.PointReading, error) {
	if err := s.record(ctx, "weather"); err != nil {
		return feeds.PointReading{}, err
	}
	return s.weather, s.weatherErr
}

func (s *stubSampler) Marine(ctx context.Context, _, _ float64) (feeds.PointReading, error) {
	if err := s.record(ctx, "marine"); err != nil {
		return feeds.PointReading{}, err
	}
	return s.marine, s.marineErr
}

func (s *stubSampler) AirQuality(ctx context.Context, _, _ float64) (feeds.PointReading, error) {
	if err := s.record(ctx, "air"); err != nil {
		return feeds.PointReading{}, err
	}
	return s.air, s.airErr
}

func (s *stubSampler) METAR(ctx context.Context, _ string) (feeds.StationReport, error) {
	if err := s.record(ctx, "metar"); err != nil {
		return feeds.StationReport{}, err
	}
	return s.metar, s.metarErr
}

func (s *stubSampler) TAF(ctx context.Context, _ string) (feeds.StationReport, error) {
	if err := s.record(ctx, "taf"); err != nil {
		return feeds.StationReport{}, err
	}
	return s.taf, s.tafErr
}

func (s *stubSampler) callCount(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[name]
}

func pointService(t *testing.T, sampler *stubSampler) *Situation {
	t.Helper()
	service := NewSituation(situation.NewRegistry(), situation.NewMemoryStore())
	service.now = func() time.Time { return time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC) }
	service.Sampler = sampler
	return service
}

func TestSituationPointByCoordinates(t *testing.T) {
	sampler := newStubSampler()
	service := pointService(t, sampler)

	point, err := service.Point(context.Background(), domain.PlanFree, PointQuery{Latitude: 38.77, Longitude: -9.13})
	if err != nil {
		t.Fatalf("Point: %v", err)
	}

	if point.Weather == nil || point.Weather.Values["temperature_2m"] != 22.6 {
		t.Errorf("weather = %+v", point.Weather)
	}
	// Units travel with the numbers: 3.3 means nothing without knowing it is
	// knots rather than metres per second.
	if point.Weather.Units["wind_speed_10m"] != "kn" {
		t.Errorf("wind unit = %q", point.Weather.Units["wind_speed_10m"])
	}
	if point.AirQuality == nil {
		t.Error("air quality is missing")
	}
	// Every block credits its source. Open-Meteo asks for it and the block may
	// be rendered on its own.
	if point.Weather.Attribution == "" {
		t.Error("weather has no attribution")
	}
}

func TestSituationPointFetchesBlocksConcurrently(t *testing.T) {
	sampler := newStubSampler()
	sampler.delay = 120 * time.Millisecond
	service := pointService(t, sampler)

	start := time.Now()
	if _, err := service.Point(context.Background(), domain.PlanBusiness, PointQuery{ICAO: "LPPT"}); err != nil {
		t.Fatalf("Point: %v", err)
	}
	elapsed := time.Since(start)

	// Five sequential 120ms fetches is 600ms and a page that feels broken.
	// Someone is waiting for this response, unlike the polled collectors.
	if elapsed > 400*time.Millisecond {
		t.Errorf("took %s, want the blocks fetched concurrently", elapsed)
	}
}

func TestSituationPointDegradesOneBlockAtATime(t *testing.T) {
	sampler := newStubSampler()
	sampler.marineErr = errors.New("marine upstream is down")
	service := pointService(t, sampler)

	point, err := service.Point(context.Background(), domain.PlanFree, PointQuery{Latitude: 38.77, Longitude: -9.13})
	if err != nil {
		t.Fatalf("Point returned an error for one failed block: %v", err)
	}

	// The failing block is present and honest rather than absent: the caller
	// asked for it, and "we could not reach this" is different information from
	// "you cannot have this".
	if point.Marine == nil {
		t.Fatal("the failed block was dropped entirely")
	}
	if point.Marine.Freshness == nil || point.Marine.Freshness.Status != "unknown" {
		t.Errorf("marine freshness = %+v, want unknown", point.Marine.Freshness)
	}
	// Everything else still works.
	if point.Weather == nil || point.Weather.Freshness.Status != "fresh" {
		t.Errorf("weather = %+v", point.Weather)
	}
}

func TestSituationPointResolvesPositionFromTheStation(t *testing.T) {
	sampler := newStubSampler()
	service := pointService(t, sampler)

	point, err := service.Point(context.Background(), domain.PlanBusiness, PointQuery{ICAO: "lppt"})
	if err != nil {
		t.Fatalf("Point: %v", err)
	}

	// The METAR carries the station's own coordinates, so an ICAO lookup needs
	// no airport database of its own.
	if point.Latitude != 38.77 || point.Longitude != -9.13 {
		t.Errorf("position = %v,%v", point.Latitude, point.Longitude)
	}
	if point.ICAO != "LPPT" {
		t.Errorf("ICAO = %q, want it normalised", point.ICAO)
	}
	if point.METAR == nil || point.METAR.Raw == "" {
		t.Error("the raw METAR is missing")
	}
	if point.TAF == nil || point.TAF.ValidTo.IsZero() {
		t.Error("the TAF validity window is missing")
	}
}

func TestSituationPointGatesTheAerodromeBlocksNotTheWeather(t *testing.T) {
	sampler := newStubSampler()
	service := pointService(t, sampler)

	free, err := service.Point(context.Background(), domain.PlanFree, PointQuery{ICAO: "LPPT"})
	if err != nil {
		t.Fatalf("Point on Free: %v", err)
	}

	// Backwards from intuition and correct: Open-Meteo's free tier forbids
	// commercial use, so those blocks cannot sit behind a paid plan. NOAA is US
	// public domain and can. The licence decides, not the perceived value.
	if free.Weather == nil {
		t.Error("weather is gated on Free")
	}
	if free.METAR != nil {
		t.Error("METAR is available on Free")
	}
	if free.TAF != nil {
		t.Error("TAF is available on Free")
	}
	// The station lookup still runs, because knowing where an aerodrome is, is
	// not the paid feature — the decoded report is. Skipping it would leave a
	// Free caller asking about LPPT with no weather at all.
	if free.Latitude == 0 {
		t.Error("a Free caller got no position from an ICAO query")
	}
	// The forecast is the expensive, gated call and must not be made.
	if sampler.callCount("taf") != 0 {
		t.Errorf("the gated forecast was fetched %d times on Free", sampler.callCount("taf"))
	}

	pro, err := service.Point(context.Background(), domain.PlanPro, PointQuery{ICAO: "LPPT"})
	if err != nil {
		t.Fatalf("Point on Pro: %v", err)
	}
	if pro.METAR == nil {
		t.Error("METAR is missing on Pro")
	}
}

func TestSituationPointRejectsAnUnusableQuery(t *testing.T) {
	service := pointService(t, newStubSampler())

	cases := map[string]PointQuery{
		"nothing at all":     {},
		"latitude too high":  {Latitude: 91, Longitude: 0},
		"longitude too low":  {Latitude: 0, Longitude: -181},
		"icao far too short": {ICAO: "LP"},
	}
	for name, query := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := service.Point(context.Background(), domain.PlanBusiness, query); !errors.Is(err, ErrInvalidPoint) {
				t.Errorf("err = %v, want ErrInvalidPoint", err)
			}
		})
	}
}

func TestSituationPointIsCachedBetweenCallers(t *testing.T) {
	sampler := newStubSampler()
	service := pointService(t, sampler)
	query := PointQuery{Latitude: 38.77, Longitude: -9.13}

	if _, err := service.Point(context.Background(), domain.PlanFree, query); err != nil {
		t.Fatalf("first Point: %v", err)
	}
	if _, err := service.Point(context.Background(), domain.PlanFree, query); err != nil {
		t.Fatalf("second Point: %v", err)
	}

	// Several people looking at the same airport is the normal case, and these
	// upstreams are rate-limited shared resources.
	if sampler.callCount("weather") != 1 {
		t.Errorf("the upstream was called %d times for two identical requests", sampler.callCount("weather"))
	}
}

func TestSituationPointDoesNotServeAPaidBlockToAFreeCallerFromCache(t *testing.T) {
	sampler := newStubSampler()
	service := pointService(t, sampler)
	query := PointQuery{ICAO: "LPPT"}

	if _, err := service.Point(context.Background(), domain.PlanPro, query); err != nil {
		t.Fatalf("Pro Point: %v", err)
	}
	free, err := service.Point(context.Background(), domain.PlanFree, query)
	if err != nil {
		t.Fatalf("Free Point: %v", err)
	}

	// The cache key has to carry the entitlement, or the first Pro lookup warms
	// a cache that then hands paid data to everyone behind it.
	if free.METAR != nil {
		t.Error("a Free caller was served a paid block from cache")
	}
}

func TestSituationPointBudgetCutsOffASlowUpstream(t *testing.T) {
	sampler := newStubSampler()
	// Slower than any budget a caller would set.
	sampler.delay = 400 * time.Millisecond
	service := pointService(t, sampler)

	// The budget, not the HTTP client, is what bounds the response: one
	// deadline, in one place, that a reader of this code can find.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	point, err := service.Point(ctx, domain.PlanFree, PointQuery{Latitude: 38.7, Longitude: -9.1})
	if err != nil {
		t.Fatalf("Point: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %s, want the budget to cut it off", elapsed)
	}

	// A blown budget still answers, with the blocks marked unreachable rather
	// than the whole request failing.
	if point.Weather == nil {
		t.Fatal("the weather block was dropped entirely")
	}
	if point.Weather.Freshness.Status != "unknown" {
		t.Errorf("freshness = %q, want unknown", point.Weather.Freshness.Status)
	}
}

func TestSituationPointResolvesACodeFromReferenceData(t *testing.T) {
	sampler := newStubSampler()
	store := situation.NewMemoryStore()
	if _, err := store.ReplacePlaces(context.Background(), []situation.Place{{
		Ident: "LPPT", ICAO: "LPPT", IATA: "LIS", Name: "Humberto Delgado",
		Country: "PT", Latitude: 38.7813, Longitude: -9.13592,
	}}); err != nil {
		t.Fatalf("seed places: %v", err)
	}

	service := NewSituation(situation.NewRegistry(), store)
	service.now = func() time.Time { return time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC) }
	service.Sampler = sampler

	point, err := service.Point(context.Background(), domain.PlanFree, PointQuery{ICAO: "LPPT"})
	if err != nil {
		t.Fatalf("Point: %v", err)
	}

	if point.Latitude != 38.7813 || point.Longitude != -9.13592 {
		t.Errorf("position = %v,%v", point.Latitude, point.Longitude)
	}
	if point.Station != "Humberto Delgado" {
		t.Errorf("station = %q", point.Station)
	}
	// The reference table answers this, so a Free caller no longer costs an
	// upstream request just to learn where an aerodrome is.
	if sampler.callCount("metar") != 0 {
		t.Errorf("the station upstream was called %d times despite reference data", sampler.callCount("metar"))
	}
	if point.Weather == nil {
		t.Error("weather is missing")
	}
}

func TestSituationPointResolvesAnIATACodeToo(t *testing.T) {
	store := situation.NewMemoryStore()
	if _, err := store.ReplacePlaces(context.Background(), []situation.Place{{
		Ident: "LPPT", ICAO: "LPPT", IATA: "LIS", Name: "Humberto Delgado",
		Latitude: 38.7813, Longitude: -9.13592,
	}}); err != nil {
		t.Fatalf("seed places: %v", err)
	}

	service := NewSituation(situation.NewRegistry(), store)
	service.now = func() time.Time { return time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC) }
	service.Sampler = newStubSampler()

	// Travellers know LIS; aviation systems know LPPT. Both must work.
	point, err := service.Point(context.Background(), domain.PlanFree, PointQuery{ICAO: "LIS"})
	if err != nil {
		t.Fatalf("Point: %v", err)
	}
	if point.Latitude != 38.7813 {
		t.Errorf("position = %v", point.Latitude)
	}
	if point.ICAO != "LPPT" {
		t.Errorf("ICAO = %q, want the code normalised to the aerodrome", point.ICAO)
	}
}

func TestSituationPointFallsBackToTheStationReportWithoutReferenceData(t *testing.T) {
	// An unloaded reference table is the state of a fresh deployment for its
	// first day. Falling back keeps ICAO queries working meanwhile.
	sampler := newStubSampler()
	service := pointService(t, sampler)

	point, err := service.Point(context.Background(), domain.PlanPro, PointQuery{ICAO: "LPPT"})
	if err != nil {
		t.Fatalf("Point: %v", err)
	}
	if point.Latitude != 38.77 {
		t.Errorf("position = %v, want it from the station report", point.Latitude)
	}
	if sampler.callCount("metar") == 0 {
		t.Error("the fallback did not consult the station report")
	}
}

func TestSituationPointReportsAnUnknownCode(t *testing.T) {
	sampler := newStubSampler()
	sampler.metarErr = errors.New("no metar for that station")
	service := pointService(t, sampler)

	// With no reference row and no station report there is nowhere to place
	// the request, and answering about 0,0 would be a confident lie.
	_, err := service.Point(context.Background(), domain.PlanPro, PointQuery{ICAO: "ZZZZ"})
	if !errors.Is(err, ErrUnknownPlace) {
		t.Fatalf("err = %v, want ErrUnknownPlace", err)
	}
}
