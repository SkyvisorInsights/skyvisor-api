package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
)

func TestWhatIfDelayWorsensConnection(t *testing.T) {
	t.Parallel()
	store := trips.NewMemoryStore()
	arrive := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	trip, err := store.Create(context.Background(), "acct-1", domain.CreateTrip{
		Name: "Comfortable connection",
		Segments: []domain.TripSegment{
			{FlightNumber: "TP1363", DepartureIATA: "LIS", ArrivalIATA: "LHR", ArrivesAt: arrive},
			{FlightNumber: "BA492", DepartureIATA: "LHR", ArrivalIATA: "CDG", DepartsAt: arrive.Add(2 * time.Hour)},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	engine := NewWhatIf(store, nil, nil)
	result, err := engine.Evaluate(context.Background(), "acct-1", trip.ID, domain.WhatIfRequest{
		SegmentIndex:        0,
		DelayArrivalMinutes: 90,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(result.Baseline) != 1 || result.Baseline[0].Risk != domain.RiskOK {
		t.Fatalf("baseline = %#v", result.Baseline)
	}
	if len(result.Trip.Connections) != 1 || result.Trip.Connections[0].Risk != domain.RiskMissLikely {
		t.Fatalf("after = %#v", result.Trip.Connections)
	}
	if !strings.Contains(result.Summary, "miss_likely") {
		t.Fatalf("summary = %q", result.Summary)
	}
	// Trip must not be persisted with the delayed times.
	stored, err := store.Get(context.Background(), "acct-1", trip.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !stored.Segments[0].ArrivesAt.Equal(arrive) {
		t.Fatalf("persisted arrival changed: %v", stored.Segments[0].ArrivesAt)
	}
}

func TestWhatIfValidation(t *testing.T) {
	t.Parallel()
	store := trips.NewMemoryStore()
	trip, err := store.Create(context.Background(), "acct-1", domain.CreateTrip{
		Name: "Solo",
		Segments: []domain.TripSegment{
			{FlightNumber: "TP1"},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	engine := NewWhatIf(store, nil, nil)

	if _, err := engine.Evaluate(context.Background(), "acct-1", trip.ID, domain.WhatIfRequest{SegmentIndex: 3, DelayDepartureMinutes: 10}); err != ErrInvalidWhatIfSegment {
		t.Fatalf("segment err = %v", err)
	}
	if _, err := engine.Evaluate(context.Background(), "acct-1", trip.ID, domain.WhatIfRequest{SegmentIndex: 0}); err != ErrWhatIfDelayRequired {
		t.Fatalf("delay required err = %v", err)
	}
	if _, err := engine.Evaluate(context.Background(), "acct-1", trip.ID, domain.WhatIfRequest{SegmentIndex: 0, DelayDepartureMinutes: -1}); err != ErrInvalidWhatIfDelay {
		t.Fatalf("invalid delay err = %v", err)
	}
}
