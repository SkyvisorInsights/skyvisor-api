package services

import (
	"context"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
)

func TestOperationsDashboardReportsRealRiskAndFreshness(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	watchStore := watches.NewMemoryStore()
	tripStore := trips.NewMemoryStore()
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	delay := 42
	flight := domain.Flight{
		Number:                "FX100",
		Status:                "active",
		DepartureIATA:         "MEM",
		ArrivalIATA:           "CDG",
		DepartureDelayMinutes: &delay,
		UpdatedAt:             now.Add(-30 * time.Second),
	}
	if _, err := watchStore.Create(ctx, "account-1", domain.CreateWatch{FlightNumber: "FX100"}, &flight); err != nil {
		t.Fatalf("create watch: %v", err)
	}
	if _, err := tripStore.Create(ctx, "account-1", domain.CreateTrip{
		Name: "Priority cargo",
		Segments: []domain.TripSegment{
			{FlightNumber: "FX100", ArrivalIATA: "CDG", ArrivesAt: now.Add(2 * time.Hour)},
			{FlightNumber: "FX200", DepartureIATA: "CDG", DepartsAt: now.Add(2*time.Hour + 35*time.Minute)},
		},
	}); err != nil {
		t.Fatalf("create trip: %v", err)
	}

	service := NewOperations(watchStore, tripStore)
	service.now = func() time.Time { return now }
	dashboard, err := service.Dashboard(ctx, "account-1")
	if err != nil {
		t.Fatalf("Dashboard: %v", err)
	}
	if dashboard.Summary.ActiveWatches != 1 || dashboard.Summary.FlightsAtRisk != 1 {
		t.Fatalf("summary = %#v", dashboard.Summary)
	}
	if dashboard.Summary.AtRiskConnections != 1 {
		t.Fatalf("at-risk connections = %d", dashboard.Summary.AtRiskConnections)
	}
	if len(dashboard.Attention) != 2 || dashboard.Attention[0].Severity != "critical" {
		t.Fatalf("attention = %#v", dashboard.Attention)
	}
	if dashboard.Freshness.Status != "fresh" || dashboard.Freshness.FreshRecords != 1 {
		t.Fatalf("freshness = %#v", dashboard.Freshness)
	}
}

func TestOperationsDashboardDoesNotLeakOtherAccounts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	watchStore := watches.NewMemoryStore()
	tripStore := trips.NewMemoryStore()
	flight := domain.Flight{Number: "FX999", Status: "cancelled", UpdatedAt: time.Now().UTC()}
	if _, err := watchStore.Create(ctx, "other-account", domain.CreateWatch{FlightNumber: "FX999"}, &flight); err != nil {
		t.Fatalf("create watch: %v", err)
	}

	dashboard, err := NewOperations(watchStore, tripStore).Dashboard(ctx, "account-1")
	if err != nil {
		t.Fatalf("Dashboard: %v", err)
	}
	if dashboard.Summary.ActiveWatches != 0 || len(dashboard.Attention) != 0 {
		t.Fatalf("dashboard leaked another account: %#v", dashboard)
	}
}
