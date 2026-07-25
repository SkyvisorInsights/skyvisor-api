package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/services"
	"github.com/go-chi/chi/v5"
)

func airportBoardHandler(source aviation.Source) http.HandlerFunc {
	flights := services.NewFlights(source)
	return func(w http.ResponseWriter, r *http.Request) {
		q := services.AirportBoardQuery{
			IATA:      chi.URLParam(r, "iata"),
			Direction: r.URL.Query().Get("direction"),
			Status:    r.URL.Query().Get("status"),
		}
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				q.Limit = n
			}
		}
		board, err := flights.AirportBoard(r.Context(), q)
		switch {
		case errors.Is(err, services.ErrInvalidAirport):
			writeError(w, http.StatusUnprocessableEntity, "invalid_airport", "Use a 3-letter IATA airport code such as LIS")
			return
		case errors.Is(err, services.ErrInvalidDirection):
			writeError(w, http.StatusUnprocessableEntity, "invalid_direction", "direction must be arrivals, departures, or both")
			return
		case errors.Is(err, aviation.ErrUnavailable):
			writeError(w, http.StatusServiceUnavailable, "provider_unavailable", "Flight provider is not configured")
			return
		case err != nil:
			slog.ErrorContext(r.Context(), "airport board", "error", err, "iata", strings.ToUpper(q.IATA))
			writeError(w, http.StatusBadGateway, "provider_error", "Unable to load airport board")
			return
		}
		writeJSON(w, http.StatusOK, board)
	}
}
