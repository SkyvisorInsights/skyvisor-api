package services

import (
	"context"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestAirportBoardBothSides(t *testing.T) {
	t.Parallel()
	source := aviation.StaticSource{
		Flights: map[string]domain.Flight{
			"TP1363": {Number: "TP1363", Status: "scheduled", DepartureIATA: "LIS", ArrivalIATA: "LHR"},
			"BA492":  {Number: "BA492", Status: "active", DepartureIATA: "LHR", ArrivalIATA: "LIS"},
			"EI552":  {Number: "EI552", Status: "scheduled", DepartureIATA: "DUB", ArrivalIATA: "AMS"},
		},
	}
	svc := NewFlights(source)
	board, err := svc.AirportBoard(context.Background(), AirportBoardQuery{IATA: "lis", Direction: "both"})
	if err != nil {
		t.Fatalf("AirportBoard: %v", err)
	}
	if board.IATA != "LIS" {
		t.Fatalf("IATA = %q", board.IATA)
	}
	if len(board.Arrivals) != 1 || board.Arrivals[0].Number != "BA492" {
		t.Fatalf("arrivals = %#v", board.Arrivals)
	}
	if len(board.Departures) != 1 || board.Departures[0].Number != "TP1363" {
		t.Fatalf("departures = %#v", board.Departures)
	}
}

func TestAirportBoardRejectsBadIATA(t *testing.T) {
	t.Parallel()
	svc := NewFlights(aviation.StaticSource{})
	_, err := svc.AirportBoard(context.Background(), AirportBoardQuery{IATA: "LISBON"})
	if err != ErrInvalidAirport {
		t.Fatalf("err = %v, want ErrInvalidAirport", err)
	}
}
