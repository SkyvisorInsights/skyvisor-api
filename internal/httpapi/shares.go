package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/shares"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func createShare(shareStore shares.Store, watchStore watches.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if shareStore == nil || watchStore == nil {
			writeError(w, http.StatusServiceUnavailable, "shares_unavailable", "Share links are not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		watchID := chi.URLParam(r, "id")
		if _, err := uuid.Parse(watchID); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_watch_id", "Watch ID must be a UUID")
			return
		}
		items, err := watchStore.List(r.Context(), account.ID)
		if err != nil {
			slog.ErrorContext(r.Context(), "list watches for share", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to create share link")
			return
		}
		var matched *domain.Watch
		for i := range items {
			if items[i].ID == watchID {
				matched = &items[i]
				break
			}
		}
		if matched == nil {
			writeError(w, http.StatusNotFound, "watch_not_found", "Watch not found")
			return
		}
		label := optionalShareLabel(r)
		link, err := shareStore.Create(r.Context(), account.ID, watchID, matched.FlightNumber, label, 48*time.Hour)
		if err != nil {
			slog.ErrorContext(r.Context(), "create share", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to create share link")
			return
		}
		writeJSON(w, http.StatusCreated, link)
	}
}

func optionalShareLabel(r *http.Request) string {
	if r.Body == nil {
		return ""
	}
	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil || len(strings.TrimSpace(string(body))) == 0 {
		return ""
	}
	var payload struct {
		Label string `json:"label"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Label)
}

func revokeShare(shareStore shares.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if shareStore == nil {
			writeError(w, http.StatusServiceUnavailable, "shares_unavailable", "Share links are not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		token := chi.URLParam(r, "token")
		err := shareStore.Revoke(r.Context(), account.ID, token)
		if errors.Is(err, shares.ErrNotFound) {
			writeError(w, http.StatusNotFound, "share_not_found", "Share link not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to revoke share link")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func publicShare(shareStore shares.Store, flights aviation.Source) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if shareStore == nil {
			writeError(w, http.StatusServiceUnavailable, "shares_unavailable", "Share links are not configured")
			return
		}
		token := chi.URLParam(r, "token")
		record, err := shareStore.GetByToken(r.Context(), token)
		if errors.Is(err, shares.ErrExpired) {
			writeError(w, http.StatusGone, "share_expired", "This share link has expired")
			return
		}
		if errors.Is(err, shares.ErrNotFound) {
			writeError(w, http.StatusNotFound, "share_not_found", "Share link not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to load share link")
			return
		}
		view := domain.PublicShare{
			FlightNumber: record.FlightNumber,
			Flight:       record.Snapshot,
			ExpiresAt:    record.ExpiresAt,
			Label:        record.Label,
		}
		if flights != nil && record.FlightNumber != "" {
			if live, liveErr := flights.Flight(r.Context(), record.FlightNumber); liveErr == nil {
				copyFlight := live
				view.Flight = &copyFlight
			}
		}
		writeJSON(w, http.StatusOK, view)
	}
}
