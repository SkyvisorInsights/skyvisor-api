package httpapi

import (
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/auth"
	"github.com/SkyvisorInsights/skyvisor-api/internal/billing"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
)

func createCheckout(service *billing.Service, accountsStore accounts.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil || !service.Configured() {
			writeError(w, http.StatusServiceUnavailable, "billing_unavailable", "Stripe billing is not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		if domain.IsPaidPlan(account.Plan) {
			writeError(w, http.StatusConflict, "already_paid", "This account is already on a paid plan")
			return
		}
		principal, _ := auth.PrincipalFromContext(r.Context())
		session, err := service.CreateCheckoutSession(r.Context(), account.ID, principal.Email, account.StripeCustomerID)
		if err != nil {
			slog.ErrorContext(r.Context(), "stripe checkout", "error", err)
			writeError(w, http.StatusBadGateway, "billing_error", "Unable to start checkout")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": session.ID, "url": session.URL})
	}
}

func createPortal(service *billing.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil || !service.Configured() {
			writeError(w, http.StatusServiceUnavailable, "billing_unavailable", "Stripe billing is not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		session, err := service.CreatePortalSession(r.Context(), account.StripeCustomerID)
		if errors.Is(err, billing.ErrPortalUnavailable) {
			writeError(w, http.StatusConflict, "no_customer", "Subscribe first to manage billing in the Stripe portal")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "stripe portal", "error", err)
			writeError(w, http.StatusBadGateway, "billing_error", "Unable to open the billing portal")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": session.ID, "url": session.URL})
	}
}

func devActivatePro(service *billing.Service, accountsStore accounts.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil || !service.DevMode() {
			writeError(w, http.StatusNotFound, "not_found", "Not found")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		updated, err := accountsStore.SetPlan(r.Context(), account.ID, domain.PlanPro, "dev_customer", "dev_subscription")
		if err != nil {
			slog.ErrorContext(r.Context(), "dev activate pro", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to activate Pro")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"account": updated, "entitlements": updated.Entitlements(0)})
	}
}

func devActivateBusiness(service *billing.Service, accountsStore accounts.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil || !service.DevMode() {
			writeError(w, http.StatusNotFound, "not_found", "Not found")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		updated, err := accountsStore.SetPlan(r.Context(), account.ID, domain.PlanBusiness, "dev_customer_biz", "dev_subscription_biz")
		if err != nil {
			slog.ErrorContext(r.Context(), "dev activate business", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to activate Business")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"account": updated, "entitlements": updated.Entitlements(0)})
	}
}

func stripeWebhook(service *billing.Service, accountsStore accounts.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			writeError(w, http.StatusServiceUnavailable, "billing_unavailable", "Stripe billing is not configured")
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_body", "Unable to read webhook body")
			return
		}
		event, err := service.ParseWebhook(body, r.Header.Get("Stripe-Signature"))
		if errors.Is(err, billing.ErrInvalidWebhook) {
			writeError(w, http.StatusBadRequest, "invalid_signature", "Invalid Stripe signature")
			return
		}
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "billing_unavailable", "Stripe billing is not configured")
			return
		}

		switch event.Type {
		case "checkout.session.completed":
			completed, parseErr := billing.ParseCheckoutCompleted(event.Data.Object)
			if parseErr != nil {
				slog.ErrorContext(r.Context(), "parse checkout completed", "error", parseErr)
				writeError(w, http.StatusBadRequest, "invalid_event", "Unable to parse checkout session")
				return
			}
			if _, err := accountsStore.SetPlan(r.Context(), completed.AccountID, domain.PlanPro, completed.CustomerID, completed.SubscriptionID); err != nil {
				slog.ErrorContext(r.Context(), "activate pro from checkout", "error", err, "account_id", completed.AccountID)
				writeError(w, http.StatusInternalServerError, "internal_error", "Unable to activate Pro")
				return
			}
		case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted":
			sub, parseErr := billing.ParseSubscriptionEvent(event.Data.Object)
			if parseErr != nil {
				slog.ErrorContext(r.Context(), "parse subscription event", "error", parseErr)
				writeError(w, http.StatusBadRequest, "invalid_event", "Unable to parse subscription")
				return
			}
			accountID := sub.AccountID
			if accountID == "" && sub.CustomerID != "" {
				if account, lookupErr := accountsStore.GetByStripeCustomer(r.Context(), sub.CustomerID); lookupErr == nil {
					accountID = account.ID
				}
			}
			if accountID == "" {
				slog.WarnContext(r.Context(), "subscription event without account", "type", event.Type, "subscription_id", sub.SubscriptionID)
				writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
				return
			}
			plan := domain.PlanFree
			if event.Type != "customer.subscription.deleted" && billing.IsProStatus(sub.Status) {
				plan = domain.PlanPro
			}
			if _, err := accountsStore.SetPlan(r.Context(), accountID, plan, sub.CustomerID, sub.SubscriptionID); err != nil {
				slog.ErrorContext(r.Context(), "apply subscription plan", "error", err, "account_id", accountID, "plan", plan)
				writeError(w, http.StatusInternalServerError, "internal_error", "Unable to update plan")
				return
			}
		case "invoice.payment_failed":
			slog.WarnContext(r.Context(), "stripe invoice payment failed", "payload_len", len(event.Data.Object))
		default:
			// Acknowledge unknown events so Stripe does not retry forever.
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

func entitlementsPayload(account accounts.Account, watchStore watches.Store, r *http.Request) domain.Entitlements {
	active := 0
	if watchStore != nil {
		if count, err := watchStore.CountActive(r.Context(), account.ID); err == nil {
			active = count
		}
	}
	return account.Entitlements(active)
}

func meHandler(watchStore watches.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"account":      account,
			"identity":     principal,
			"entitlements": entitlementsPayload(account, watchStore, r),
		})
	}
}

func updatePreferences(accountsStore accounts.Store, watchStore watches.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		var input domain.Preferences
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		if input.EmailAlerts == nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_preferences", "Provide email_alerts")
			return
		}
		updated, err := accountsStore.SetEmailAlerts(r.Context(), account.ID, *input.EmailAlerts)
		if err != nil {
			slog.ErrorContext(r.Context(), "update preferences", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to update preferences")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"account":      updated,
			"entitlements": entitlementsPayload(updated, watchStore, r),
		})
	}
}
