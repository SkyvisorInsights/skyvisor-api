package services

import (
	"context"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestIsCargoRelevant(t *testing.T) {
	t.Parallel()
	if !IsCargoRelevant(domain.Flight{Number: "FX123", Airline: "FedEx"}) {
		t.Fatal("FX should be cargo")
	}
	if !IsCargoRelevant(domain.Flight{Number: "TP1", AircraftIATA: "77F"}) {
		t.Fatal("77F freighter should be cargo")
	}
	if IsCargoRelevant(domain.Flight{Number: "TP1363", Airline: "TAP", AircraftIATA: "321"}) {
		t.Fatal("passenger TAP should not be cargo")
	}
}

func TestLogisticsOverviewFindsDisruptions(t *testing.T) {
	t.Parallel()
	delay := 45
	source := aviation.StaticSource{
		Flights: map[string]domain.Flight{
			"FX100": {Number: "FX100", Status: "active", Airline: "FedEx", DepartureIATA: "MEM", ArrivalIATA: "CDG", DepartureDelayMinutes: &delay},
			"FX200": {Number: "FX200", Status: "cancelled", Airline: "FedEx", DepartureIATA: "MEM", ArrivalIATA: "LHR"},
			"TP1":   {Number: "TP1", Status: "active", Airline: "TAP", DepartureIATA: "LIS", ArrivalIATA: "OPO"},
		},
	}
	svc := NewLogistics(source)
	report, err := svc.Overview(context.Background(), domain.LogisticsQuery{Airline: "FX", Limit: 20})
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	if len(report.CargoFlights) < 1 {
		t.Fatalf("cargo = %#v", report.CargoFlights)
	}
	if len(report.Disruptions) < 1 {
		t.Fatalf("disruptions = %#v", report.Disruptions)
	}
}
