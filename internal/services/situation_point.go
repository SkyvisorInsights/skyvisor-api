package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/feeds"
	"golang.org/x/sync/errgroup"
)

var (
	// ErrInvalidPoint means the request named no usable place.
	ErrInvalidPoint = errors.New("invalid situation point query")

	// ErrPointUnavailable means this deployment has no point sampler wired.
	ErrPointUnavailable = errors.New("point lookups are not configured")

	// ErrUnknownPlace means the code could not be resolved to a position.
	ErrUnknownPlace = errors.New("unknown aerodrome code")
)

// PointSampler is the set of on-demand upstreams. An interface so the service
// is testable without the network.
type PointSampler interface {
	Weather(ctx context.Context, latitude, longitude float64) (feeds.PointReading, error)
	Marine(ctx context.Context, latitude, longitude float64) (feeds.PointReading, error)
	AirQuality(ctx context.Context, latitude, longitude float64) (feeds.PointReading, error)
	METAR(ctx context.Context, icao string) (feeds.StationReport, error)
	TAF(ctx context.Context, icao string) (feeds.StationReport, error)
}

// PointQuery names a place, either by coordinates or by aerodrome.
type PointQuery struct {
	Latitude  float64
	Longitude float64
	ICAO      string
}

const (
	// pointBudget bounds the whole response. Someone is waiting for it, unlike
	// the polled collectors, so a slow upstream drops out rather than holding
	// the page.
	pointBudget = 6 * time.Second

	pointCacheEntries = 512
	pointCacheTTL     = 5 * time.Minute
)

// Attribution per upstream, carried on each block because a client may render
// one alone and both providers ask for credit.
const (
	openMeteoAttribution = "Open-Meteo"
	noaaAttribution      = "NOAA Aviation Weather Center"
)

func (q PointQuery) normalise() (PointQuery, error) {
	q.ICAO = strings.ToUpper(strings.TrimSpace(q.ICAO))

	if q.ICAO != "" {
		if len(q.ICAO) < 3 || len(q.ICAO) > 4 {
			return PointQuery{}, fmt.Errorf("%w: an ICAO code is three or four letters", ErrInvalidPoint)
		}
		return q, nil
	}

	if q.Latitude == 0 && q.Longitude == 0 {
		return PointQuery{}, fmt.Errorf("%w: give lat and lon, or an icao code", ErrInvalidPoint)
	}
	if q.Latitude < -90 || q.Latitude > 90 {
		return PointQuery{}, fmt.Errorf("%w: latitude must be between -90 and 90", ErrInvalidPoint)
	}
	if q.Longitude < -180 || q.Longitude > 180 {
		return PointQuery{}, fmt.Errorf("%w: longitude must be between -180 and 180", ErrInvalidPoint)
	}
	return q, nil
}

// cacheKey includes the plan.
//
// Without it the first Pro lookup warms a cache that then hands paid blocks to
// every Free caller behind it — a gate that holds on the first request and
// leaks on the second.
func (q PointQuery) cacheKey(plan domain.Plan) string {
	if q.ICAO != "" {
		return string(plan) + "|icao|" + q.ICAO
	}
	return fmt.Sprintf("%s|%.3f,%.3f", plan, q.Latitude, q.Longitude)
}

// Point returns everything known about one location right now.
//
// Blocks are fetched concurrently and fail independently: one slow or broken
// upstream degrades its own block rather than the response.
func (s *Situation) Point(ctx context.Context, plan domain.Plan, query PointQuery) (domain.SituationPoint, error) {
	// Validated before the configuration check: a malformed request is the
	// caller's mistake whatever the server happens to have wired, and telling
	// them the service is unavailable would send them looking in the wrong
	// place.
	query, err := query.normalise()
	if err != nil {
		return domain.SituationPoint{}, err
	}
	if s.Sampler == nil {
		return domain.SituationPoint{}, ErrPointUnavailable
	}

	key := query.cacheKey(plan)
	if cached, ok := s.points.Get(key); ok {
		return cached.(domain.SituationPoint), nil
	}

	// Aerodrome blocks are Pro. Backwards from intuition and correct:
	// Open-Meteo's free tier forbids commercial use so it cannot sit behind a
	// paid plan, while NOAA is US public domain and can. The licence decides,
	// not the perceived value.
	byStation := query.ICAO != ""
	includeStation := byStation && domain.IsPaidPlan(plan)

	budgetCtx, cancel := context.WithTimeout(ctx, pointBudget)
	defer cancel()

	point := domain.SituationPoint{
		Latitude:    query.Latitude,
		Longitude:   query.Longitude,
		ICAO:        query.ICAO,
		GeneratedAt: s.now(),
	}

	// A code has to become a position before the coordinate services can be
	// asked anything.
	//
	// The reference table answers this without touching the network, which
	// matters for a Free caller: the alternative is fetching a station report
	// they are not entitled to see, purely to learn where an aerodrome is.
	if byStation {
		resolved := false
		if place, ok, err := s.store.LookupPlace(ctx, query.ICAO); err == nil && ok {
			point.Latitude, point.Longitude = place.Latitude, place.Longitude
			point.Station = place.Name
			// Normalised to the aerodrome's own ICAO, so a caller who passed an
			// IATA code gets back something aviation systems recognise.
			if place.ICAO != "" {
				point.ICAO = place.ICAO
			}
			resolved = true
		}

		// A fresh deployment has no reference data for its first day, and the
		// station report carries its own coordinates. Falling back keeps ICAO
		// queries working meanwhile.
		if !resolved || includeStation {
			metar, err := s.Sampler.METAR(budgetCtx, point.ICAO)
			if err == nil && !resolved {
				point.Latitude, point.Longitude = metar.Latitude, metar.Longitude
				point.Station = metar.Name
				resolved = true
			}
			if includeStation {
				point.METAR = blockFromStation(metar, err, noaaAttribution, s.now())
			}
		}

		// Nowhere to place the request. Answering about 0,0 would be a
		// confident lie about the Gulf of Guinea.
		if !resolved {
			return domain.SituationPoint{}, fmt.Errorf("%w: %s", ErrUnknownPlace, query.ICAO)
		}
	}

	// With no usable position there is nothing to ask the coordinate services.
	hasPosition := point.Latitude != 0 || point.Longitude != 0

	group, groupCtx := errgroup.WithContext(budgetCtx)

	// Each goroutine fills its own variable and the results are assigned after
	// Wait. Writing distinct struct fields concurrently is safe in Go, but a
	// reader has to know that to believe it; this way the synchronisation is
	// visible rather than inferred.
	var weather, marine, air, taf *domain.SituationPointBlock

	if hasPosition {
		latitude, longitude := point.Latitude, point.Longitude
		group.Go(func() error {
			reading, err := s.Sampler.Weather(groupCtx, latitude, longitude)
			weather = blockFromReading(reading, err, openMeteoAttribution, s.now())
			return nil
		})
		group.Go(func() error {
			reading, err := s.Sampler.Marine(groupCtx, latitude, longitude)
			marine = blockFromReading(reading, err, openMeteoAttribution, s.now())
			return nil
		})
		group.Go(func() error {
			reading, err := s.Sampler.AirQuality(groupCtx, latitude, longitude)
			air = blockFromReading(reading, err, openMeteoAttribution, s.now())
			return nil
		})
	}

	if includeStation {
		group.Go(func() error {
			forecast, err := s.Sampler.TAF(groupCtx, query.ICAO)
			taf = blockFromStation(forecast, err, noaaAttribution, s.now())
			return nil
		})
	}

	// Every goroutine returns nil: a failing block is recorded on the block
	// itself, and returning an error here would discard the blocks that worked.
	_ = group.Wait()

	point.Weather, point.Marine, point.AirQuality, point.TAF = weather, marine, air, taf

	s.points.Put(key, point)
	return point, nil
}

// blockFromReading renders an Open-Meteo answer, or an honest gap.
func blockFromReading(reading feeds.PointReading, err error, attribution string, now time.Time) *domain.SituationPointBlock {
	if err != nil {
		return unknownBlock(attribution)
	}
	return &domain.SituationPointBlock{
		Values:      reading.Values,
		Units:       reading.Units,
		ObservedAt:  reading.ObservedAt,
		Freshness:   freshnessAt(reading.ObservedAt, now),
		Attribution: attribution,
	}
}

func blockFromStation(report feeds.StationReport, err error, attribution string, now time.Time) *domain.SituationPointBlock {
	if err != nil {
		return unknownBlock(attribution)
	}
	return &domain.SituationPointBlock{
		Values:      report.Values,
		Attributes:  report.Attributes,
		Raw:         report.Raw,
		ObservedAt:  report.ObservedAt,
		ValidFrom:   report.ValidFrom,
		ValidTo:     report.ValidTo,
		Freshness:   freshnessAt(report.ObservedAt, now),
		Attribution: attribution,
	}
}

// unknownBlock is a block the caller asked for and we could not reach.
//
// Present rather than absent: "we could not reach this" is different
// information from "you cannot have this", and a client showing a gap is more
// honest than one showing nothing.
func unknownBlock(attribution string) *domain.SituationPointBlock {
	return &domain.SituationPointBlock{
		Freshness:   &domain.DataFreshness{Status: "unknown"},
		Attribution: attribution,
	}
}

// pointStaleAfter is when a point observation stops being current. These
// services publish every fifteen minutes to an hour.
const pointStaleAfter = 90 * time.Minute

func freshnessAt(observedAt, now time.Time) *domain.DataFreshness {
	if observedAt.IsZero() {
		return &domain.DataFreshness{Status: "unknown"}
	}

	age := now.Sub(observedAt)
	if age < 0 {
		age = 0
	}
	freshness := &domain.DataFreshness{
		Status:     "fresh",
		ObservedAt: observedAt.UTC(),
		AgeSeconds: int(age.Seconds()),
		StaleAfter: int(pointStaleAfter.Seconds()),
	}
	if age > pointStaleAfter {
		freshness.Status = "stale"
	}
	return freshness
}

var _ PointSampler = (*feeds.Point)(nil)
