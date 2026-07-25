package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/integrations"
	"github.com/SkyvisorInsights/skyvisor-api/internal/operations"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func listOperationalCases(store operations.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireOperationsAccount(w, r, store)
		if !ok {
			return
		}
		items, err := store.ListCases(r.Context(), account.ID, r.URL.Query().Get("status"))
		if err != nil {
			slog.ErrorContext(r.Context(), "list operational cases", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to list operational cases")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": items})
	}
}

func createOperationalCase(store operations.Store, hooks *integrations.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireOperationsAccount(w, r, store)
		if !ok {
			return
		}
		var input domain.CreateOperationalCase
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		item, err := store.CreateCase(r.Context(), account.ID, requestActor(r, account.ID), input)
		if writeOperationsError(w, r, err) {
			return
		}
		dispatchWebhook(r.Context(), hooks, account.ID, "case.created", item)
		writeJSON(w, http.StatusCreated, item)
	}
}

func getOperationalCase(store operations.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireOperationsAccount(w, r, store)
		if !ok || !validUUIDParam(w, chi.URLParam(r, "id"), "case") {
			return
		}
		item, err := store.GetCase(r.Context(), account.ID, chi.URLParam(r, "id"))
		if writeOperationsError(w, r, err) {
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func updateOperationalCase(store operations.Store, hooks *integrations.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireOperationsAccount(w, r, store)
		if !ok || !validUUIDParam(w, chi.URLParam(r, "id"), "case") {
			return
		}
		var input domain.UpdateOperationalCase
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		item, err := store.UpdateCase(r.Context(), account.ID, chi.URLParam(r, "id"), requestActor(r, account.ID), input)
		if writeOperationsError(w, r, err) {
			return
		}
		dispatchWebhook(r.Context(), hooks, account.ID, "case.updated", item)
		writeJSON(w, http.StatusOK, item)
	}
}

func createDecisionRecord(store operations.Store, hooks *integrations.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireOperationsAccount(w, r, store)
		caseID := chi.URLParam(r, "id")
		if !ok || !validUUIDParam(w, caseID, "case") {
			return
		}
		var input domain.CreateDecisionRecord
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		item, err := store.CreateDecision(r.Context(), account.ID, caseID, requestActor(r, account.ID), input)
		if writeOperationsError(w, r, err) {
			return
		}
		dispatchWebhook(r.Context(), hooks, account.ID, "decision.proposed", item)
		writeJSON(w, http.StatusCreated, item)
	}
}

func recordDecisionAction(store operations.Store, hooks *integrations.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireOperationsAccount(w, r, store)
		caseID, decisionID := chi.URLParam(r, "id"), chi.URLParam(r, "decisionID")
		if !ok || !validUUIDParam(w, caseID, "case") || !validUUIDParam(w, decisionID, "decision") {
			return
		}
		var input domain.RecordDecisionAction
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		item, err := store.RecordAction(r.Context(), account.ID, caseID, decisionID, requestActor(r, account.ID), input)
		if writeOperationsError(w, r, err) {
			return
		}
		dispatchWebhook(r.Context(), hooks, account.ID, "decision."+item.State, item)
		writeJSON(w, http.StatusOK, item)
	}
}

func recordDecisionOutcome(store operations.Store, hooks *integrations.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireOperationsAccount(w, r, store)
		caseID, decisionID := chi.URLParam(r, "id"), chi.URLParam(r, "decisionID")
		if !ok || !validUUIDParam(w, caseID, "case") || !validUUIDParam(w, decisionID, "decision") {
			return
		}
		var input domain.RecordDecisionOutcome
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		item, err := store.RecordOutcome(r.Context(), account.ID, caseID, decisionID, requestActor(r, account.ID), input)
		if writeOperationsError(w, r, err) {
			return
		}
		dispatchWebhook(r.Context(), hooks, account.ID, "decision.evaluated", item)
		writeJSON(w, http.StatusOK, item)
	}
}

func dispatchWebhook(ctx context.Context, service *integrations.Service, accountID, eventType string, payload any) {
	if service != nil {
		deliveryCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		service.Dispatch(deliveryCtx, accountID, eventType, payload)
	}
}

func decisionTrustMetrics(store operations.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := requireOperationsAccount(w, r, store)
		if !ok {
			return
		}
		metrics, err := store.TrustMetrics(r.Context(), account.ID)
		if err != nil {
			slog.ErrorContext(r.Context(), "load decision trust metrics", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to load decision trust metrics")
			return
		}
		writeJSON(w, http.StatusOK, metrics)
	}
}

func requireOperationsAccount(w http.ResponseWriter, r *http.Request, store operations.Store) (accounts.Account, bool) {
	if store == nil {
		writeError(w, http.StatusServiceUnavailable, "operations_unavailable", "Operational cases are not configured")
		return accounts.Account{}, false
	}
	account, ok := accounts.FromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
		return accounts.Account{}, false
	}
	if !account.Entitlements(0).CanAccessLogistics {
		writeJSON(w, http.StatusPaymentRequired, map[string]any{
			"error":        map[string]string{"code": "operations_requires_business", "message": "Operational cases and decision governance require a Business plan."},
			"entitlements": account.Entitlements(0),
		})
		return accounts.Account{}, false
	}
	return account, true
}

func requestActor(r *http.Request, accountID string) operations.Actor {
	actorType := "human"
	if strings.EqualFold(r.Header.Get(domain.ClientHeaderName), domain.ClientHeaderMCP) {
		actorType = "agent"
	}
	return operations.Actor{ID: accountID, Type: actorType}
}

func validUUIDParam(w http.ResponseWriter, value, kind string) bool {
	if _, err := uuid.Parse(value); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_"+kind+"_id", kind+" ID must be a UUID")
		return false
	}
	return true
}

func writeOperationsError(w http.ResponseWriter, r *http.Request, err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, operations.ErrNotFound):
		writeError(w, http.StatusNotFound, "operational_record_not_found", "Operational record not found")
	case errors.Is(err, operations.ErrInvalid), errors.Is(err, operations.ErrInvalidTransition):
		writeError(w, http.StatusUnprocessableEntity, "invalid_operational_record", err.Error())
	default:
		slog.ErrorContext(r.Context(), "write operational record", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Unable to update operational record")
	}
	return true
}
