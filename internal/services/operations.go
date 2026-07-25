package services

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/connections"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
)

const dashboardStaleAfter = 2 * time.Minute

// Operations builds the authenticated command-center view from records that
// already belong to the account. It deliberately does not fabricate shipment,
// financial, prediction, or outcome metrics that have not been collected yet.
type Operations struct {
	watches watches.Store
	trips   trips.Store
	now     func() time.Time
}

func NewOperations(watchStore watches.Store, tripStore trips.Store) *Operations {
	return &Operations{watches: watchStore, trips: tripStore, now: time.Now}
}

func (s *Operations) Dashboard(ctx context.Context, accountID string) (domain.OperationsDashboard, error) {
	if s == nil || s.watches == nil || s.trips == nil {
		return domain.OperationsDashboard{}, fmt.Errorf("operations stores are not configured")
	}
	watchItems, err := s.watches.List(ctx, accountID)
	if err != nil {
		return domain.OperationsDashboard{}, fmt.Errorf("list watches: %w", err)
	}
	tripItems, err := s.trips.List(ctx, accountID)
	if err != nil {
		return domain.OperationsDashboard{}, fmt.Errorf("list trips: %w", err)
	}

	now := s.now().UTC()
	dashboard := domain.OperationsDashboard{
		Attention:   make([]domain.OperationsAttention, 0),
		Watches:     make([]domain.OperationsWatch, 0, len(watchItems)),
		Connections: make([]domain.OperationsConnection, 0),
		Freshness: domain.OperationsFreshness{
			Provider:          "aviationstack",
			StaleAfterSeconds: int(dashboardStaleAfter.Seconds()),
		},
		GeneratedAt: now,
	}
	dashboard.Summary.ActiveWatches = len(watchItems)
	dashboard.Summary.Trips = len(tripItems)

	for _, watch := range watchItems {
		view := operationWatch(watch, now)
		dashboard.Watches = append(dashboard.Watches, view)
		accumulateFreshness(&dashboard.Freshness, view.UpdatedAt, view.FreshnessStatus)
		if attention, ok := watchAttention(watch); ok {
			dashboard.Attention = append(dashboard.Attention, attention)
			dashboard.Summary.FlightsAtRisk++
			if attention.Kind == "cancelled" {
				dashboard.Summary.CancelledFlights++
			}
			if attention.Kind == "late_inbound" {
				dashboard.Summary.LateInboundFlights++
			}
		}
	}

	for i := range tripItems {
		connections.Annotate(&tripItems[i])
		for _, connection := range tripItems[i].Connections {
			if connection.Risk == domain.RiskOK {
				continue
			}
			item := domain.OperationsConnection{
				TripID:         tripItems[i].ID,
				TripName:       tripItems[i].Name,
				FromFlight:     connection.FromFlight,
				ToFlight:       connection.ToFlight,
				Airport:        connection.FromIATA,
				LayoverMinutes: connection.LayoverMinutes,
				Risk:           connection.Risk,
				Reason:         connection.Reason,
			}
			dashboard.Connections = append(dashboard.Connections, item)
			if connection.Risk == domain.RiskTight || connection.Risk == domain.RiskMissLikely {
				dashboard.Summary.AtRiskConnections++
				dashboard.Attention = append(dashboard.Attention, connectionAttention(tripItems[i], connection))
			}
		}
	}

	sort.SliceStable(dashboard.Attention, func(i, j int) bool {
		left, right := severityRank(dashboard.Attention[i].Severity), severityRank(dashboard.Attention[j].Severity)
		if left == right {
			return dashboard.Attention[i].UpdatedAt.After(dashboard.Attention[j].UpdatedAt)
		}
		return left > right
	})
	if len(dashboard.Attention) > 12 {
		dashboard.Attention = dashboard.Attention[:12]
	}
	dashboard.Freshness.Status = overallFreshness(dashboard.Freshness)
	return dashboard, nil
}

func operationWatch(watch domain.Watch, now time.Time) domain.OperationsWatch {
	updatedAt := watch.UpdatedAt.UTC()
	view := domain.OperationsWatch{
		WatchID:         watch.ID,
		FlightNumber:    watch.FlightNumber,
		FreshnessStatus: freshnessStatus(updatedAt, now),
		UpdatedAt:       updatedAt,
	}
	if watch.Flight == nil {
		return view
	}
	flight := watch.Flight
	if !flight.UpdatedAt.IsZero() {
		view.UpdatedAt = flight.UpdatedAt.UTC()
		view.FreshnessStatus = freshnessStatus(view.UpdatedAt, now)
	}
	view.Route = route(flight.DepartureIATA, flight.ArrivalIATA)
	view.Status = flight.Status
	view.DepartureGate = flight.DepartureGate
	view.ArrivalGate = flight.ArrivalGate
	view.DepartureDelayMinutes = flight.DepartureDelayMinutes
	view.ArrivalDelayMinutes = flight.ArrivalDelayMinutes
	view.InboundLateRisk = flight.Inbound != nil && flight.Inbound.LateRisk
	return view
}

func watchAttention(watch domain.Watch) (domain.OperationsAttention, bool) {
	if watch.Flight == nil {
		return domain.OperationsAttention{}, false
	}
	f := watch.Flight
	item := domain.OperationsAttention{
		ID:           "watch:" + watch.ID,
		FlightNumber: watch.FlightNumber,
		Route:        route(f.DepartureIATA, f.ArrivalIATA),
		Status:       f.Status,
		UpdatedAt:    watch.UpdatedAt,
	}
	if !f.UpdatedAt.IsZero() {
		item.UpdatedAt = f.UpdatedAt
	}
	status := strings.ToLower(strings.TrimSpace(f.Status))
	switch {
	case strings.Contains(status, "cancel"):
		item.Kind, item.Severity = "cancelled", "critical"
		item.Title = watch.FlightNumber + " was cancelled"
		item.Reason = "Review the affected trip or cargo handoff and choose an alternative."
	case strings.Contains(status, "divert"):
		item.Kind, item.Severity = "diverted", "critical"
		item.Title = watch.FlightNumber + " was diverted"
		item.Reason = "Confirm the arrival station and downstream handoff."
	case f.Inbound != nil && f.Inbound.LateRisk:
		item.Kind, item.Severity = "late_inbound", "high"
		item.Title = watch.FlightNumber + " has a late inbound aircraft"
		item.Reason = strings.TrimSpace(f.Inbound.Message)
		if item.Reason == "" {
			item.Reason = "The assigned aircraft may arrive too late for the planned departure."
		}
	case maxDelay(f) >= 30:
		item.Kind, item.Severity = "delayed", "high"
		item.Title = fmt.Sprintf("%s is delayed %d minutes", watch.FlightNumber, maxDelay(f))
		item.Reason = "Check the next connection, handoff, and notification deadlines."
	case maxDelay(f) >= 15:
		item.Kind, item.Severity = "delayed", "medium"
		item.Title = fmt.Sprintf("%s is delayed %d minutes", watch.FlightNumber, maxDelay(f))
		item.Reason = "Monitor for downstream connection or SLA impact."
	default:
		return domain.OperationsAttention{}, false
	}
	return item, true
}

func connectionAttention(trip domain.Trip, risk domain.ConnectionRisk) domain.OperationsAttention {
	severity := "high"
	if risk.Risk == domain.RiskMissLikely {
		severity = "critical"
	}
	return domain.OperationsAttention{
		ID:           "connection:" + trip.ID + ":" + risk.FromFlight + ":" + risk.ToFlight,
		Kind:         "connection",
		Severity:     severity,
		Title:        risk.FromFlight + " → " + risk.ToFlight + " needs attention",
		FlightNumber: risk.ToFlight,
		Route:        route(risk.FromIATA, risk.ToIATA),
		Status:       risk.Risk,
		Reason:       risk.Reason,
		UpdatedAt:    trip.CreatedAt,
	}
}

func maxDelay(f *domain.Flight) int {
	max := 0
	if f.DepartureDelayMinutes != nil && *f.DepartureDelayMinutes > max {
		max = *f.DepartureDelayMinutes
	}
	if f.ArrivalDelayMinutes != nil && *f.ArrivalDelayMinutes > max {
		max = *f.ArrivalDelayMinutes
	}
	return max
}

func freshnessStatus(updatedAt, now time.Time) string {
	if updatedAt.IsZero() {
		return "unknown"
	}
	if now.Sub(updatedAt) > dashboardStaleAfter {
		return "stale"
	}
	return "fresh"
}

func accumulateFreshness(summary *domain.OperationsFreshness, observedAt time.Time, status string) {
	switch status {
	case "fresh":
		summary.FreshRecords++
	case "stale":
		summary.StaleRecords++
	default:
		summary.UnknownRecords++
	}
	if observedAt.IsZero() {
		return
	}
	if summary.LatestObservationAt.IsZero() || observedAt.After(summary.LatestObservationAt) {
		summary.LatestObservationAt = observedAt
	}
	if summary.OldestObservationAt.IsZero() || observedAt.Before(summary.OldestObservationAt) {
		summary.OldestObservationAt = observedAt
	}
}

func overallFreshness(f domain.OperationsFreshness) string {
	if f.StaleRecords > 0 {
		return "stale"
	}
	if f.FreshRecords > 0 && f.UnknownRecords == 0 {
		return "fresh"
	}
	return "unknown"
}

func severityRank(severity string) int {
	switch severity {
	case "critical":
		return 4
	case "high":
		return 3
	case "medium":
		return 2
	default:
		return 1
	}
}

func route(from, to string) string {
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	if from == "" && to == "" {
		return ""
	}
	return from + " → " + to
}
