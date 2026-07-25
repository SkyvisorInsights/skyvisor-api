package httpapi

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/integrations"
	"github.com/go-chi/chi/v5"
)

func listWebhookIntegrations(service *integrations.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireIntegrationAccount(w, r, service)
		if !ok {
			return
		}
		items, err := service.List(r.Context(), account.ID)
		if err != nil {
			slog.ErrorContext(r.Context(), "list webhook integrations", "error", err)
			writeError(w, 500, "internal_error", "Unable to list webhook integrations")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": items})
	}
}

func createWebhookIntegration(service *integrations.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireIntegrationAccount(w, r, service)
		if !ok {
			return
		}
		var input domain.CreateWebhookIntegration
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		created, err := service.Create(r.Context(), account.ID, input)
		if errors.Is(err, integrations.ErrInvalid) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_webhook", err.Error())
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "create webhook integration", "error", err)
			writeError(w, 500, "internal_error", "Unable to create webhook integration")
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func deleteWebhookIntegration(service *integrations.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireIntegrationAccount(w, r, service)
		if !ok || !validUUIDParam(w, chi.URLParam(r, "id"), "integration") {
			return
		}
		err := service.Delete(r.Context(), account.ID, chi.URLParam(r, "id"))
		if errors.Is(err, integrations.ErrNotFound) {
			writeError(w, 404, "integration_not_found", "Webhook integration not found")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "delete webhook integration", "error", err)
			writeError(w, 500, "internal_error", "Unable to delete webhook integration")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func testWebhookIntegration(service *integrations.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireIntegrationAccount(w, r, service)
		if !ok || !validUUIDParam(w, chi.URLParam(r, "id"), "integration") {
			return
		}
		delivery, err := service.Test(r.Context(), account.ID, chi.URLParam(r, "id"))
		if errors.Is(err, integrations.ErrNotFound) {
			writeError(w, 404, "integration_not_found", "Webhook integration not found")
			return
		}
		if err != nil {
			writeJSON(w, http.StatusBadGateway, delivery)
			return
		}
		writeJSON(w, http.StatusOK, delivery)
	}
}

func requireIntegrationAccount(w http.ResponseWriter, r *http.Request, service *integrations.Service) (accounts.Account, bool) {
	if service == nil {
		writeError(w, http.StatusServiceUnavailable, "integrations_unavailable", "Webhook integrations require WEBHOOK_SIGNING_KEY")
		return accounts.Account{}, false
	}
	account, ok := accounts.FromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
		return accounts.Account{}, false
	}
	if !account.Entitlements(0).CanAccessLogistics {
		writeJSON(w, http.StatusPaymentRequired, map[string]any{"error": map[string]string{"code": "integrations_require_business", "message": "Workflow integrations require a Business plan."}, "entitlements": account.Entitlements(0)})
		return accounts.Account{}, false
	}
	return account, true
}
