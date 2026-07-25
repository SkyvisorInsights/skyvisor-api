package connections

import (
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

const (
	// Default minimum connection times used when airport-specific MCT is unknown.
	sameAirportMCT = 50 * time.Minute
	tightWindow    = 75 * time.Minute
)

// Annotate fills Connection risks and per-segment risk labels on a trip.
// It prefers live estimated times when present, otherwise scheduled segment times.
func Annotate(trip *domain.Trip) {
	if trip == nil || len(trip.Segments) < 2 {
		trip.Connections = nil
		return
	}
	connections := make([]domain.ConnectionRisk, 0, len(trip.Segments)-1)
	for i := 0; i < len(trip.Segments)-1; i++ {
		from := trip.Segments[i]
		to := trip.Segments[i+1]
		risk := evaluate(from, to)
		connections = append(connections, risk)
		// Surface the tighter of inbound/outbound labels on the arriving/departing legs.
		trip.Segments[i].ConnectionRisk = mergeRisk(trip.Segments[i].ConnectionRisk, risk.Risk)
		trip.Segments[i+1].ConnectionRisk = mergeRisk(trip.Segments[i+1].ConnectionRisk, risk.Risk)
	}
	trip.Connections = connections
}

func evaluate(from, to domain.TripSegment) domain.ConnectionRisk {
	risk := domain.ConnectionRisk{
		FromFlight: from.FlightNumber,
		ToFlight:   to.FlightNumber,
		FromIATA:   arrivalAirport(from),
		ToIATA:     departureAirport(to),
		Risk:       domain.RiskUnknown,
		Reason:     "Missing arrival or departure times for this connection",
	}

	arrive := arrivalTime(from)
	depart := departureTime(to)
	if arrive.IsZero() || depart.IsZero() {
		return risk
	}
	layover := depart.Sub(arrive)
	minutes := int(layover.Minutes())
	risk.LayoverMinutes = minutes
	if layover <= 0 {
		risk.Risk = domain.RiskMissLikely
		risk.Reason = "The next flight departs before the previous flight arrives"
		return risk
	}

	// Different airports without enough buffer is almost always a miss.
	if risk.FromIATA != "" && risk.ToIATA != "" && risk.FromIATA != risk.ToIATA {
		if layover < 2*time.Hour {
			risk.Risk = domain.RiskMissLikely
			risk.Reason = "Connection changes airports with less than 2 hours"
			return risk
		}
		risk.Risk = domain.RiskTight
		risk.Reason = "Inter-airport connection — allow extra transfer time"
		return risk
	}

	switch {
	case layover < sameAirportMCT:
		risk.Risk = domain.RiskMissLikely
		risk.Reason = "Layover is under 50 minutes"
	case layover < tightWindow:
		risk.Risk = domain.RiskTight
		risk.Reason = "Layover is tight for a same-airport connection"
	default:
		risk.Risk = domain.RiskOK
		risk.Reason = "Layover looks comfortable"
	}
	return risk
}

func arrivalTime(segment domain.TripSegment) time.Time {
	if segment.Live != nil {
		if !segment.Live.EstimatedArrival.IsZero() {
			return segment.Live.EstimatedArrival
		}
		if !segment.Live.ActualArrival.IsZero() {
			return segment.Live.ActualArrival
		}
	}
	return segment.ArrivesAt
}

func departureTime(segment domain.TripSegment) time.Time {
	if segment.Live != nil {
		if !segment.Live.EstimatedDeparture.IsZero() {
			return segment.Live.EstimatedDeparture
		}
		if !segment.Live.ActualDeparture.IsZero() {
			return segment.Live.ActualDeparture
		}
		if !segment.Live.ScheduledAt.IsZero() {
			return segment.Live.ScheduledAt
		}
	}
	return segment.DepartsAt
}

func arrivalAirport(segment domain.TripSegment) string {
	if segment.Live != nil && segment.Live.ArrivalIATA != "" {
		return segment.Live.ArrivalIATA
	}
	return segment.ArrivalIATA
}

func departureAirport(segment domain.TripSegment) string {
	if segment.Live != nil && segment.Live.DepartureIATA != "" {
		return segment.Live.DepartureIATA
	}
	return segment.DepartureIATA
}

func mergeRisk(current, next string) string {
	rank := map[string]int{
		"":                    0,
		domain.RiskOK:         1,
		domain.RiskUnknown:    2,
		domain.RiskTight:      3,
		domain.RiskMissLikely: 4,
	}
	if rank[next] > rank[current] {
		return next
	}
	return current
}
