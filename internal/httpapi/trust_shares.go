package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/operations"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trustshares"
	"github.com/go-chi/chi/v5"
)

func createTrustShare(opsStore operations.Store, shareStore trustshares.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireOperationsAccount(w, r, opsStore)
		if !ok {
			return
		}
		if shareStore == nil {
			writeError(w, http.StatusServiceUnavailable, "trust_shares_unavailable", "Trust sharing is not configured")
			return
		}
		var input domain.CreateTrustShare
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil && !errors.Is(err, io.EOF) {
				writeError(w, http.StatusBadRequest, "invalid_body", "Request body must be a JSON object")
				return
			}
		}
		if input.TTLHours < 0 || input.TTLHours > domain.TrustShareMaxTTLHours {
			writeError(w, http.StatusBadRequest, "invalid_ttl_hours",
				"ttl_hours must be between 1 and 720")
			return
		}
		metrics, err := opsStore.TrustMetrics(r.Context(), account.ID)
		if err != nil {
			slog.ErrorContext(r.Context(), "load trust metrics for share", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to load decision trust metrics")
			return
		}
		link, err := shareStore.Create(r.Context(), account.ID, metrics,
			strings.TrimSpace(input.Label), input.IncludeFinancials,
			time.Duration(input.TTLHours)*time.Hour)
		if err != nil {
			slog.ErrorContext(r.Context(), "create trust share", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to create trust share")
			return
		}
		writeJSON(w, http.StatusCreated, link)
	}
}

func listTrustShares(opsStore operations.Store, shareStore trustshares.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireOperationsAccount(w, r, opsStore)
		if !ok {
			return
		}
		if shareStore == nil {
			writeJSON(w, http.StatusOK, map[string]any{"data": []domain.TrustShareLink{}})
			return
		}
		links, err := shareStore.ListByAccount(r.Context(), account.ID)
		if err != nil {
			slog.ErrorContext(r.Context(), "list trust shares", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to list trust shares")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": links})
	}
}

func revokeTrustShare(opsStore operations.Store, shareStore trustshares.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireOperationsAccount(w, r, opsStore)
		if !ok {
			return
		}
		if shareStore == nil {
			writeError(w, http.StatusNotFound, "not_found", "Trust share not found")
			return
		}
		// A token belonging to another account is reported as absent so a
		// caller cannot confirm that it exists.
		if err := shareStore.Revoke(r.Context(), account.ID, chi.URLParam(r, "token")); err != nil {
			if errors.Is(err, trustshares.ErrNotFound) {
				writeError(w, http.StatusNotFound, "not_found", "Trust share not found")
				return
			}
			slog.ErrorContext(r.Context(), "revoke trust share", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to revoke trust share")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func publicTrustShare(shareStore trustshares.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Never let a published trust report enter a search index or a shared
		// cache. This is set before any branch so both the hit and the miss
		// path carry it.
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		w.Header().Set("Cache-Control", "no-store")
		if shareStore == nil {
			writeError(w, http.StatusNotFound, "not_found", "Trust report not found")
			return
		}
		report, err := shareStore.GetByToken(r.Context(), chi.URLParam(r, "token"))
		if err != nil {
			// Unknown, revoked, and expired all land here with one identical
			// response body.
			writeError(w, http.StatusNotFound, "not_found", "Trust report not found")
			return
		}
		writeJSON(w, http.StatusOK, report)
	}
}
