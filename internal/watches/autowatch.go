package watches

import (
	"context"
	"errors"
	"log/slog"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// AutoStart creates watches for trip segments up to the account's entitlement.
// Failures never block trip creation; they are reported in AutoWatchResult.
func AutoStart(ctx context.Context, account accounts.Account, trip domain.Trip, store Store, flights aviation.Source) domain.AutoWatchResult {
	result := domain.AutoWatchResult{Started: []string{}}
	if store == nil || len(trip.Segments) == 0 {
		return result
	}
	for _, segment := range trip.Segments {
		number := segment.FlightNumber
		if number == "" {
			continue
		}
		active, err := store.CountActive(ctx, account.ID)
		if err != nil {
			slog.ErrorContext(ctx, "auto-watch count", "error", err)
			result.Skipped = append(result.Skipped, domain.AutoWatchSkipped{FlightNumber: number, Reason: "internal_error"})
			continue
		}
		if !account.Entitlements(active).CanCreateWatch {
			result.Skipped = append(result.Skipped, domain.AutoWatchSkipped{
				FlightNumber: number,
				Reason:       "watch_limit_reached",
			})
			continue
		}

		var flight *domain.Flight
		if flights != nil {
			lookedUp, flightErr := flights.Flight(ctx, number)
			if flightErr == nil {
				copyFlight := lookedUp
				flight = &copyFlight
			}
		}

		_, err = store.Create(ctx, account.ID, domain.CreateWatch{
			FlightNumber: number,
			TripID:       trip.ID,
		}, flight)
		if errors.Is(err, ErrAlreadyWatching) {
			result.Skipped = append(result.Skipped, domain.AutoWatchSkipped{
				FlightNumber: number,
				Reason:       "already_watching",
			})
			continue
		}
		if err != nil {
			slog.ErrorContext(ctx, "auto-watch create", "error", err, "flight", number)
			result.Skipped = append(result.Skipped, domain.AutoWatchSkipped{
				FlightNumber: number,
				Reason:       "create_failed",
			})
			continue
		}
		result.Started = append(result.Started, number)
		// Refresh local entitlement view after each create.
		active++
		if account.Plan == domain.PlanFree && active >= domain.FreeWatchLimit {
			// Remaining segments will be skipped with watch_limit_reached.
		}
	}
	return result
}
