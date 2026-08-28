package httpapi

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/assistant"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/services"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
	"github.com/SkyvisorInsights/skyvisor-api/internal/usage"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func whatIfHandler(tripStore trips.Store, flights aviation.Source, ai assistant.Service, usageStore usage.Store) http.HandlerFunc {
	engine := services.NewWhatIf(tripStore, flights, ai)
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		if ai != nil && !consumeAssistantUsage(usageStore, account, w, r) {
			return
		}
		tripID := chi.URLParam(r, "id")
		if _, err := uuid.Parse(tripID); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_trip_id", "Trip ID must be a UUID")
			return
		}
		var req domain.WhatIfRequest
		if err := decodeJSON(w, r, &req); err != nil {
			return
		}
		ctx := assistant.WithPlan(r.Context(), account.Plan)
		result, err := engine.Evaluate(ctx, account.ID, tripID, req)
		switch {
		case errors.Is(err, trips.ErrNotFound):
			writeError(w, http.StatusNotFound, "trip_not_found", "Trip not found")
		case errors.Is(err, services.ErrInvalidWhatIfSegment):
			writeError(w, http.StatusUnprocessableEntity, "invalid_segment", "segment_index is out of range for this trip")
		case errors.Is(err, services.ErrWhatIfDelayRequired):
			writeError(w, http.StatusUnprocessableEntity, "delay_required", "Provide delay_departure_minutes and/or delay_arrival_minutes")
		case errors.Is(err, services.ErrInvalidWhatIfDelay):
			writeError(w, http.StatusUnprocessableEntity, "invalid_delay", "Delay minutes must be between 0 and 1440")
		case err != nil:
			slog.ErrorContext(r.Context(), "what-if", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to evaluate scenario")
		default:
			writeJSON(w, http.StatusOK, result)
		}
	}
}
