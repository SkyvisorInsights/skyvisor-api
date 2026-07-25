package services

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// Known cargo airline IATA codes (freighter / express operators).
var cargoAirlines = map[string]struct{}{
	"FX": {}, "5X": {}, "5Y": {}, "CK": {}, "CV": {}, "PO": {}, "QI": {},
	"7L": {}, "MB": {}, "K4": {}, "GJ": {}, "RU": {}, "HT": {}, "D0": {},
	"8C": {}, "N8": {}, "AB": {}, // some mixed; AB kept for demo flexibility
}

// Freighter-ish aircraft IATA codes.
var freighterAircraft = map[string]struct{}{
	"74F": {}, "74Y": {}, "74N": {}, "77F": {}, "77X": {}, "75F": {},
	"76F": {}, "73F": {}, "A3F": {}, "33F": {}, "32F": {}, "M1F": {},
}

// Logistics builds Business-tier cargo and disruption snapshots.
type Logistics struct {
	flights *Flights
}

func NewLogistics(source aviation.Source) *Logistics {
	return &Logistics{flights: NewFlights(source)}
}

// Overview returns cargo-focused flights plus disruption signals.
func (l *Logistics) Overview(ctx context.Context, q domain.LogisticsQuery) (domain.LogisticsOverview, error) {
	limit := q.Limit
	if limit <= 0 || limit > 100 {
		limit = 60
	}
	airline := strings.ToUpper(strings.TrimSpace(q.Airline))
	airport := strings.ToUpper(strings.TrimSpace(q.Airport))

	sample, err := l.sampleFlights(ctx, airline, airport, limit)
	if err != nil {
		return domain.LogisticsOverview{}, err
	}

	cargo := make([]domain.Flight, 0, len(sample))
	disruptions := make([]domain.LogisticsDisruption, 0)
	for _, flight := range sample {
		if !IsCargoRelevant(flight) && airline == "" {
			continue
		}
		if airline != "" && !strings.EqualFold(flight.Airline, airline) && !strings.HasPrefix(strings.ToUpper(flight.Number), airline) {
			// Keep if airline filter matched via List already; still include.
		}
		if IsCargoRelevant(flight) || airline != "" {
			cargo = append(cargo, flight)
		}
		if d, ok := disruptionFor(flight); ok {
			disruptions = append(disruptions, d)
		}
	}

	return domain.LogisticsOverview{
		CargoFlights: cargo,
		Disruptions:  disruptions,
		Airline:      airline,
		Airport:      airport,
		SampleSize:   len(sample),
		GeneratedAt:  time.Now().UTC(),
	}, nil
}

func (l *Logistics) sampleFlights(ctx context.Context, airline, airport string, limit int) ([]domain.Flight, error) {
	if airline != "" {
		return l.flights.List(ctx, aviation.ListQuery{Airline: airline, Limit: limit})
	}
	if airport != "" {
		arr, err := l.flights.List(ctx, aviation.ListQuery{ArrIATA: airport, Limit: limit / 2})
		if err != nil {
			return nil, err
		}
		dep, err := l.flights.List(ctx, aviation.ListQuery{DepIATA: airport, Limit: limit / 2})
		if err != nil {
			return nil, err
		}
		return append(arr, dep...), nil
	}
	// Default: sample a few major cargo carriers.
	out := make([]domain.Flight, 0, limit)
	for code := range cargoAirlines {
		part, err := l.flights.List(ctx, aviation.ListQuery{Airline: code, Limit: 8})
		if err != nil {
			continue
		}
		out = append(out, part...)
		if len(out) >= limit {
			break
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// IsCargoRelevant reports whether a flight looks cargo/express oriented.
func IsCargoRelevant(f domain.Flight) bool {
	num := strings.ToUpper(strings.TrimSpace(f.Number))
	for code := range cargoAirlines {
		if strings.HasPrefix(num, code) {
			return true
		}
	}
	ac := strings.ToUpper(strings.TrimSpace(f.AircraftIATA))
	if _, ok := freighterAircraft[ac]; ok {
		return true
	}
	name := strings.ToLower(f.Airline)
	if strings.Contains(name, "cargo") || strings.Contains(name, "freight") || strings.Contains(name, "express") {
		return true
	}
	return false
}

func disruptionFor(f domain.Flight) (domain.LogisticsDisruption, bool) {
	status := strings.ToLower(strings.TrimSpace(f.Status))
	switch {
	case strings.Contains(status, "cancel"):
		return domain.LogisticsDisruption{
			Flight:  f,
			Kind:    "cancelled",
			Message: fmt.Sprintf("%s is cancelled — rebook freight capacity.", f.Number),
		}, true
	case strings.Contains(status, "divert"):
		return domain.LogisticsDisruption{
			Flight:  f,
			Kind:    "diverted",
			Message: fmt.Sprintf("%s diverted — confirm arrival station for cargo.", f.Number),
		}, true
	case f.DepartureDelayMinutes != nil && *f.DepartureDelayMinutes >= 30:
		return domain.LogisticsDisruption{
			Flight:  f,
			Kind:    "delayed",
			Message: fmt.Sprintf("%s departure delay %dm — supply chain risk.", f.Number, *f.DepartureDelayMinutes),
		}, true
	case f.ArrivalDelayMinutes != nil && *f.ArrivalDelayMinutes >= 30:
		return domain.LogisticsDisruption{
			Flight:  f,
			Kind:    "delayed",
			Message: fmt.Sprintf("%s arrival delay %dm — downstream handoff risk.", f.Number, *f.ArrivalDelayMinutes),
		}, true
	case f.Inbound != nil && f.Inbound.LateRisk:
		return domain.LogisticsDisruption{
			Flight:  f,
			Kind:    "late_inbound",
			Message: fmt.Sprintf("%s inbound metal at risk — %s", f.Number, f.Inbound.Message),
		}, true
	default:
		return domain.LogisticsDisruption{}, false
	}
}
