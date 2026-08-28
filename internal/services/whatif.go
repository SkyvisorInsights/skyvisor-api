package services

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/assistant"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/connections"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
)

// WhatIf evaluates delay scenarios against a saved trip without persisting.
type WhatIf struct {
	trips     trips.Store
	flights   aviation.Source
	assistant assistant.Service
}

func NewWhatIf(tripStore trips.Store, flights aviation.Source, ai assistant.Service) *WhatIf {
	return &WhatIf{trips: tripStore, flights: flights, assistant: ai}
}

// Evaluate loads a trip, applies delay deltas to one segment, re-annotates
// connection risk, and optionally asks the grounded assistant.
func (w *WhatIf) Evaluate(ctx context.Context, accountID, tripID string, req domain.WhatIfRequest) (domain.WhatIfResult, error) {
	if w.trips == nil {
		return domain.WhatIfResult{}, ErrWhatIfUnavailable
	}
	trip, err := w.trips.Get(ctx, accountID, tripID)
	if err != nil {
		return domain.WhatIfResult{}, err
	}
	trip = cloneTrip(trip)
	if req.SegmentIndex < 0 || req.SegmentIndex >= len(trip.Segments) {
		return domain.WhatIfResult{}, ErrInvalidWhatIfSegment
	}
	if req.DelayDepartureMinutes == 0 && req.DelayArrivalMinutes == 0 {
		return domain.WhatIfResult{}, ErrWhatIfDelayRequired
	}
	if req.DelayDepartureMinutes < 0 || req.DelayArrivalMinutes < 0 ||
		req.DelayDepartureMinutes > 24*60 || req.DelayArrivalMinutes > 24*60 {
		return domain.WhatIfResult{}, ErrInvalidWhatIfDelay
	}

	enrichTrip(ctx, &trip, w.flights)
	connections.Annotate(&trip)
	baseline := append([]domain.ConnectionRisk(nil), trip.Connections...)

	applyDelay(&trip.Segments[req.SegmentIndex], req.DelayDepartureMinutes, req.DelayArrivalMinutes)
	connections.Annotate(&trip)

	result := domain.WhatIfResult{
		Trip:        trip,
		Baseline:    baseline,
		Scenario:    req,
		Summary:     summarizeWhatIf(baseline, trip.Connections, req),
		GeneratedAt: time.Now().UTC(),
	}

	question := strings.TrimSpace(req.Question)
	if question == "" {
		question = "Given this delay scenario, will I still make my connections? What should I do?"
	}
	if w.assistant != nil {
		answer, askErr := w.assistant.AskGrounded(ctx, question, assistant.BuildTripContext(trip)+"\n\nScenario: "+result.Summary)
		switch {
		case askErr == nil:
			result.Assistant = answer.Text
			result.Model = answer.Model
		default:
			// The scenario itself is still valid without commentary, so this
			// degrades rather than fails - but it must not do so silently.
			slog.WarnContext(ctx, "what-if assistant unavailable", "trip_id", tripID, "error", askErr)
		}
	}
	return result, nil
}

func applyDelay(segment *domain.TripSegment, depMins, arrMins int) {
	if depMins > 0 {
		if !segment.DepartsAt.IsZero() {
			segment.DepartsAt = segment.DepartsAt.Add(time.Duration(depMins) * time.Minute)
		}
		if segment.Live != nil {
			if !segment.Live.EstimatedDeparture.IsZero() {
				segment.Live.EstimatedDeparture = segment.Live.EstimatedDeparture.Add(time.Duration(depMins) * time.Minute)
			}
			if !segment.Live.ScheduledAt.IsZero() {
				segment.Live.ScheduledAt = segment.Live.ScheduledAt.Add(time.Duration(depMins) * time.Minute)
			}
			delay := depMins
			if segment.Live.DepartureDelayMinutes != nil {
				delay += *segment.Live.DepartureDelayMinutes
			}
			segment.Live.DepartureDelayMinutes = &delay
		}
	}
	if arrMins > 0 {
		if !segment.ArrivesAt.IsZero() {
			segment.ArrivesAt = segment.ArrivesAt.Add(time.Duration(arrMins) * time.Minute)
		}
		if segment.Live != nil {
			if !segment.Live.EstimatedArrival.IsZero() {
				segment.Live.EstimatedArrival = segment.Live.EstimatedArrival.Add(time.Duration(arrMins) * time.Minute)
			}
			delay := arrMins
			if segment.Live.ArrivalDelayMinutes != nil {
				delay += *segment.Live.ArrivalDelayMinutes
			}
			segment.Live.ArrivalDelayMinutes = &delay
		}
	}
}

func enrichTrip(ctx context.Context, trip *domain.Trip, flights aviation.Source) {
	if trip == nil || flights == nil {
		return
	}
	for i := range trip.Segments {
		number := trip.Segments[i].FlightNumber
		if number == "" {
			continue
		}
		lookupCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		flight, err := flights.Flight(lookupCtx, number)
		cancel()
		if err != nil {
			continue
		}
		copyFlight := flight
		trip.Segments[i].Live = &copyFlight
	}
}

// cloneTrip copies segments (and Live pointers) so scenario mutations never
// touch the store-backed trip.
func cloneTrip(in domain.Trip) domain.Trip {
	out := in
	if in.Segments != nil {
		out.Segments = make([]domain.TripSegment, len(in.Segments))
		copy(out.Segments, in.Segments)
		for i := range out.Segments {
			if out.Segments[i].Live != nil {
				live := *out.Segments[i].Live
				out.Segments[i].Live = &live
			}
		}
	}
	if in.Connections != nil {
		out.Connections = append([]domain.ConnectionRisk(nil), in.Connections...)
	}
	if in.AutoWatches != nil {
		aw := *in.AutoWatches
		out.AutoWatches = &aw
	}
	return out
}

func summarizeWhatIf(baseline, after []domain.ConnectionRisk, req domain.WhatIfRequest) string {
	parts := []string{
		fmt.Sprintf("Applied +%dm departure / +%dm arrival delay on segment index %d.",
			req.DelayDepartureMinutes, req.DelayArrivalMinutes, req.SegmentIndex),
	}
	worstBefore, worstAfter := worstRisk(baseline), worstRisk(after)
	parts = append(parts, fmt.Sprintf("Worst connection risk moved from %s to %s.", labelRisk(worstBefore), labelRisk(worstAfter)))
	for i := range after {
		before := domain.RiskUnknown
		if i < len(baseline) {
			before = baseline[i].Risk
		}
		if before != after[i].Risk {
			parts = append(parts, fmt.Sprintf("%s→%s: %s → %s (%s).",
				after[i].FromFlight, after[i].ToFlight, labelRisk(before), labelRisk(after[i].Risk), after[i].Reason))
		}
	}
	return strings.Join(parts, " ")
}

func worstRisk(items []domain.ConnectionRisk) string {
	rank := map[string]int{
		domain.RiskOK:         1,
		domain.RiskUnknown:    2,
		domain.RiskTight:      3,
		domain.RiskMissLikely: 4,
	}
	worst := domain.RiskOK
	for _, item := range items {
		if rank[item.Risk] > rank[worst] {
			worst = item.Risk
		}
	}
	if len(items) == 0 {
		return domain.RiskUnknown
	}
	return worst
}

func labelRisk(risk string) string {
	switch risk {
	case domain.RiskOK:
		return "ok"
	case domain.RiskTight:
		return "tight"
	case domain.RiskMissLikely:
		return "miss_likely"
	default:
		return "unknown"
	}
}
