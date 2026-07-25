package httpapi

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/devices"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func registerDevice(store devices.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeError(w, http.StatusServiceUnavailable, "devices_unavailable", "Push devices are not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		var input domain.RegisterDevice
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		device, err := store.Register(r.Context(), account.ID, input)
		if errors.Is(err, devices.ErrInvalidDevice) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_device", "Provide platform (ios|android|web) and a non-empty token")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "register device", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to register device")
			return
		}
		writeJSON(w, http.StatusCreated, device)
	}
}
