package httpapi

import (
	"log/slog"
	"net/http"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/services"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
)

func operationsDashboardHandler(watchStore watches.Store, tripStore trips.Store) http.HandlerFunc {
	service := services.NewOperations(watchStore, tripStore)
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		dashboard, err := service.Dashboard(r.Context(), account.ID)
		if err != nil {
			slog.ErrorContext(r.Context(), "build operations dashboard", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to load operations dashboard")
			return
		}
		writeJSON(w, http.StatusOK, dashboard)
	}
}
