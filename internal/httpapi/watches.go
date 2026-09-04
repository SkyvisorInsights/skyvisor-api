package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/shares"
	"github.com/SkyvisorInsights/skyvisor-api/internal/teams"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func listWatches(store watches.Store) http.HandlerFunc {
	return listWatchesWithShares(store, nil, nil)
}

func listWatchesWithShares(store watches.Store, shareStore shares.Store, teamStore teams.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeError(w, http.StatusServiceUnavailable, "watches_unavailable", "Watches are not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		items, err := store.List(r.Context(), account.ID)
		if err != nil {
			slog.ErrorContext(r.Context(), "list watches", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to list watches")
			return
		}
		if items == nil {
			items = []domain.Watch{}
		}
		seen := make(map[string]struct{}, len(items))
		for _, item := range items {
			seen[item.ID] = struct{}{}
		}
		if teamStore != nil {
			if team, teamErr := teamStore.GetByAccount(r.Context(), account.ID); teamErr == nil && team.ID != "" {
				teamWatches, listErr := store.ListByTeam(r.Context(), team.ID)
				if listErr != nil {
					slog.WarnContext(r.Context(), "list team watches", "error", listErr)
				} else {
					for _, tw := range teamWatches {
						if _, ok := seen[tw.ID]; ok {
							continue
						}
						items = append(items, tw)
						seen[tw.ID] = struct{}{}
					}
				}
			}
		}
		if shareStore != nil && len(items) > 0 {
			watchIDs := make([]string, 0, len(items))
			for i := range items {
				watchIDs = append(watchIDs, items[i].ID)
			}
			links, linkErr := shareStore.GetByWatches(r.Context(), account.ID, watchIDs)
			if linkErr != nil {
				slog.WarnContext(r.Context(), "load watch share links", "error", linkErr)
			} else {
				for i := range items {
					if link, ok := links[items[i].ID]; ok {
						copyLink := link
						items[i].Share = &copyLink
					}
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": items})
	}
}

func createWatch(store watches.Store, accountsStore accounts.Store, flights aviation.Source, teamStore teams.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeError(w, http.StatusServiceUnavailable, "watches_unavailable", "Watches are not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		var input domain.CreateWatch
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		input.FlightNumber = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(input.FlightNumber), " ", ""))
		if !flightNumberPattern.MatchString(input.FlightNumber) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_flight", "Use an IATA flight number such as TP1363")
			return
		}
		input.TripID = strings.TrimSpace(input.TripID)
		if input.TripID != "" {
			if _, err := uuid.Parse(input.TripID); err != nil {
				writeError(w, http.StatusUnprocessableEntity, "invalid_trip_id", "Trip ID must be a UUID")
				return
			}
		}

		active, err := store.CountActive(r.Context(), account.ID)
		if err != nil {
			slog.ErrorContext(r.Context(), "count watches", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to create watch")
			return
		}
		entitlements := account.Entitlements(active)
		if !entitlements.CanCreateWatch {
			writeJSON(w, http.StatusPaymentRequired, map[string]any{
				"error": map[string]string{
					"code":    "watch_limit_reached",
					"message": "Free accounts can watch up to 5 flights at a time. Upgrade to Pro for unlimited watches.",
				},
				"entitlements": entitlements,
			})
			return
		}

		if input.ShareWithTeam {
			if !account.Entitlements(active).CanTeamShare || teamStore == nil {
				writeJSON(w, http.StatusPaymentRequired, map[string]any{
					"error": map[string]string{
						"code":    "team_requires_business",
						"message": "Sharing watches with a team requires Business.",
					},
					"entitlements": account.Entitlements(active),
				})
				return
			}
			team, teamErr := teamStore.GetByAccount(r.Context(), account.ID)
			if teamErr != nil {
				writeError(w, http.StatusUnprocessableEntity, "no_team", "Create or join a team before sharing watches")
				return
			}
			input.TeamID = team.ID
		}

		var flight *domain.Flight
		if flights != nil {
			lookedUp, flightErr := flights.Flight(r.Context(), input.FlightNumber)
			switch {
			case flightErr == nil:
				copyFlight := lookedUp
				flight = &copyFlight
			case errors.Is(flightErr, aviation.ErrNotFound):
				// Allow watching a future flight number even if provider has no row yet.
			case errors.Is(flightErr, aviation.ErrUnavailable):
				// Provider optional for create; worker will enrich later.
			default:
				slog.WarnContext(r.Context(), "watch initial flight lookup", "error", flightErr)
			}
		}

		created, err := store.Create(r.Context(), account.ID, input, flight)
		if errors.Is(err, watches.ErrAlreadyWatching) {
			writeError(w, http.StatusConflict, "already_watching", "That flight is already on your watch list")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "create watch", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to create watch")
			return
		}

		// Soft trial: first free-plan watch marks the trial as used so the
		// second concurrent watch is the paywall moment.
		if account.Plan == domain.PlanFree && !account.ProTrialUsed && accountsStore != nil {
			_ = accountsStore.MarkProTrialUsed(r.Context(), account.ID)
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func deleteWatch(store watches.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeError(w, http.StatusServiceUnavailable, "watches_unavailable", "Watches are not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		id := chi.URLParam(r, "id")
		if _, err := uuid.Parse(id); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_watch_id", "Watch ID must be a UUID")
			return
		}
		err := store.Delete(r.Context(), account.ID, id)
		if errors.Is(err, watches.ErrNotFound) {
			writeError(w, http.StatusNotFound, "watch_not_found", "Watch not found")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "delete watch", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to delete watch")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
