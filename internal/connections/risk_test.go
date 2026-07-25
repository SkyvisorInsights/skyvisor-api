package connections

import (
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestAnnotateConnectionRisk(t *testing.T) {
	t.Parallel()
	arrive := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	trip := domain.Trip{
		Segments: []domain.TripSegment{
			{FlightNumber: "TP1363", ArrivalIATA: "LHR", ArrivesAt: arrive},
			{
				FlightNumber:  "BA492",
				DepartureIATA: "LHR",
				ArrivalIATA:   "LHR",
				DepartsAt:     arrive.Add(40 * time.Minute),
				ArrivesAt:     arrive.Add(2 * time.Hour),
			},
			{
				FlightNumber:  "AF123",
				DepartureIATA: "LHR",
				DepartsAt:     arrive.Add(4 * time.Hour), // 2h layover → ok
			},
		},
	}

	Annotate(&trip)
	if len(trip.Connections) != 2 {
		t.Fatalf("connections = %d, want 2", len(trip.Connections))
	}
	if trip.Connections[0].Risk != domain.RiskMissLikely {
		t.Fatalf("first risk = %q, want miss_likely", trip.Connections[0].Risk)
	}
	if trip.Connections[1].Risk != domain.RiskOK {
		t.Fatalf("second risk = %q, want ok", trip.Connections[1].Risk)
	}
}
